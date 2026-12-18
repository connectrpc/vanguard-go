// Copyright 2023-2026 Buf Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package vanguard

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectgzip"
	"connectrpc.com/connect/v2/connectproto"
	testv1 "connectrpc.com/vanguard/internal/gen/vanguard/test/v1"
	"connectrpc.com/vanguard/internal/gen/vanguard/test/v1/testv1connect"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/genproto/googleapis/api/httpbody"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestMount_RESTRequests(t *testing.T) {
	t.Parallel()

	type input struct {
		method        string
		path          string
		values        url.Values
		body          proto.Message
		meta          http.Header
		unknownLength bool
	}
	type output struct {
		code    int
		body    any
		rawBody string
		meta    http.Header
		aborted bool
	}
	type testRequest struct {
		name   string
		input  input
		stream testStream
		output output
	}
	testRequests := []testRequest{{
		name: "ListShelves-GetNilRequest",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves",
			body:   nil,
		},
		stream: testStream{
			method: testv1connect.LibraryServiceListShelvesProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.ListShelvesRequest{},
				}},
				{out: &testMsgOut{
					msg: &testv1.ListShelvesResponse{},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.ListShelvesResponse{},
		},
	}, {
		name: "GetBook",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
			body:   nil,
			meta: http.Header{
				"Message": []string{"hello"},
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			reqHeader: http.Header{
				"Message": []string{"hello"},
			},
			rspHeader: http.Header{
				"Message": []string{"world"},
			},
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/1/books/1"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{Name: "shelves/1/books/1"},
			meta: http.Header{
				"Message": []string{"world"},
			},
		},
	}, {
		name: "GetBook-EscapedPath",
		input: input{
			method: http.MethodGet,
			path:   "/v1/%73helves/a%2Fb/books/c%20d",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/a%2Fb/books/c d"},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/a%2Fb/books/c d"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{Name: "shelves/a%2Fb/books/c d"},
		},
	}, {
		name: "ListBooks-JSONNameQuery",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books?pageSize=10&page_token=abc",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceListBooksProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.ListBooksRequest{Parent: "shelves/1", PageSize: 10, PageToken: "abc"},
				}},
				{out: &testMsgOut{
					msg: &testv1.ListBooksResponse{NextPageToken: "def"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.ListBooksResponse{NextPageToken: "def"},
		},
	}, {
		name: "GetBook-ColonInName",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/my:weird:id",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/my:weird:id"},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/1/books/my:weird:id"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{Name: "shelves/1/books/my:weird:id"},
		},
	}, {
		name: "ListCheckouts-ColonBeforeVerb",
		input: input{
			method: http.MethodGet,
			path:   "/v2/shelves/1/books/a:b:checkouts",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceListCheckoutsProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.ListCheckoutsRequest{Name: "shelves/1/books/a:b"},
				}},
				{out: &testMsgOut{
					msg: &testv1.ListCheckoutsResponse{Checkouts: []*testv1.Checkout{{Id: 1}}},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: `[{"id": "1", "books": []}]`,
		},
	}, {
		name: "GetBook-NotAllowed",
		input: input{
			method: http.MethodPut,
			path:   "/v1/shelves/1/books/1",
		},
		output: output{
			code: http.StatusMethodNotAllowed,
			body: &status.Status{
				Code:    int32(connect.CodeUnimplemented),
				Message: "HTTP method PUT not allowed",
			},
			meta: http.Header{
				"Allow": []string{"DELETE, GET, PATCH"},
			},
		},
	}, {
		name: "GetBook-ErrorAfterSend",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					err: connect.NewError(connect.CodeInternal, "late failure"),
				}},
			},
		},
		output: output{
			code:    http.StatusOK,
			aborted: true,
		},
	}, {
		name: "GetBook-Error",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
			body:   nil,
			meta: http.Header{
				"Message": []string{"hello"},
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					err: connect.NewError(connect.CodePermissionDenied, "permission denied"),
				}},
			},
		},
		output: output{
			code: http.StatusForbidden,
			body: &status.Status{
				Code:    int32(connect.CodePermissionDenied),
				Message: "permission denied",
			},
		},
	}, {
		name: "GetBook-UnknownCode",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					err: connect.NewError(connect.CodeUnauthenticated+1, "beyond the known codes"),
				}},
			},
		},
		output: output{
			code: http.StatusInternalServerError,
			body: &status.Status{
				Code:    int32(connect.CodeUnauthenticated + 1),
				Message: "beyond the known codes",
			},
		},
	}, {
		name: "GetBook-SendHeadersFirst",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{sendHeaders: true},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/1/books/1"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{Name: "shelves/1/books/1"},
			meta: http.Header{
				"Content-Type": []string{"application/json"},
			},
		},
	}, {
		name: "GetBook-UnexpectedBody",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
			body:   &testv1.GetBookRequest{Name: "ignored"},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
					err: connect.NewError(connect.CodeInvalidArgument, ""),
				}},
			},
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: "request should have no body",
			},
		},
	}, {
		name: "GetBook-UnknownLengthEmpty",
		input: input{
			method:        http.MethodGet,
			path:          "/v1/shelves/1/books/1",
			unknownLength: true,
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/1/books/1"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{Name: "shelves/1/books/1"},
		},
	}, {
		name: "GetBook-UnknownLengthBody",
		input: input{
			method:        http.MethodGet,
			path:          "/v1/shelves/1/books/1",
			body:          &testv1.GetBookRequest{Name: "ignored"},
			unknownLength: true,
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
					err: connect.NewError(connect.CodeInvalidArgument, ""),
				}},
			},
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: "request should have no body",
			},
		},
	}, {
		name: "GetBook-InvalidTimeout",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
			meta: http.Header{
				"X-Server-Timeout": []string{"soon"},
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: `invalid timeout "soon": strconv.ParseFloat: parsing "soon": invalid syntax`,
			},
		},
	}, {
		name: "GetBook-NegativeTimeout",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
			meta: http.Header{
				"X-Server-Timeout": []string{"-1"},
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: `invalid timeout "-1": must be a non-negative number of seconds`,
			},
		},
	}, {
		name: "GetBook-NaNTimeout",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
			meta: http.Header{
				"X-Server-Timeout": []string{"NaN"},
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: `invalid timeout "NaN": must be a non-negative number of seconds`,
			},
		},
	}, {
		name: "GetBook-UnboundedTimeout",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
			meta: http.Header{
				"X-Server-Timeout": []string{"1e400"},
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/1/books/1"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{Name: "shelves/1/books/1"},
		},
	}, {
		name: "GetBook-DeadlineExceeded",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
				{out: &testMsgOut{
					err: fmt.Errorf("lookup: %w", context.DeadlineExceeded),
				}},
			},
		},
		output: output{
			code: http.StatusGatewayTimeout,
			body: &status.Status{
				Code:    int32(connect.CodeDeadlineExceeded),
				Message: "lookup: context deadline exceeded",
			},
		},
	}, {
		name: "GetBook-NoResponse",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves/1/books/1",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetBookProcedure,
			rspHeader: http.Header{
				"Message": []string{"world"},
			},
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetBookRequest{Name: "shelves/1/books/1"},
				}},
			},
		},
		output: output{
			code: http.StatusInternalServerError,
			body: &status.Status{
				Code:    int32(connect.CodeInternal),
				Message: "handler sent no response message",
			},
			meta: http.Header{
				"Message": []string{"world"},
			},
		},
	}, {
		name: "CreateBook",
		input: input{
			method: http.MethodPost,
			path:   "/v1/shelves/1/books",
			values: url.Values{
				"bookId":     []string{"1"},
				"request_id": []string{"2"},
			},
			body: &testv1.Book{
				Title:  "The Art of Computer Programming",
				Author: "Donald E. Knuth",
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceCreateBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.CreateBookRequest{
						Parent:    "shelves/1",
						BookId:    "1",
						RequestId: "2",
						Book: &testv1.Book{
							Title:  "The Art of Computer Programming",
							Author: "Donald E. Knuth",
						},
					},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{
						Title:  "The Art of Computer Programming",
						Author: "Donald E. Knuth",
					},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{
				Title:  "The Art of Computer Programming",
				Author: "Donald E. Knuth",
			},
		},
	}, {
		name: "CreateBook-NoBody",
		input: input{
			method: http.MethodPost,
			path:   "/v1/shelves/1/books",
			values: url.Values{"bookId": []string{"1"}},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceCreateBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.CreateBookRequest{},
					err: connect.NewError(connect.CodeInvalidArgument, ""),
				}},
			},
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: "decode request: zero-length payload is not a valid JSON object",
			},
		},
	}, {
		name: "MoveBooks",
		input: input{
			method: http.MethodPost,
			path:   "/v2/shelves/1/books:move",
			body: &httpbody.HttpBody{
				ContentType: "application/json",
				Data:        ([]byte)(`["book1", "book2", "book3", "book4"]`),
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceMoveBooksProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.MoveBooksRequest{
						NewParent: "shelves/1",
						Books:     []string{"book1", "book2", "book3", "book4"},
					},
				}},
				{out: &testMsgOut{
					msg: &testv1.MoveBooksResponse{},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.MoveBooksResponse{},
		},
	}, {
		name: "ListCheckouts",
		input: input{
			method: http.MethodGet,
			path:   "/v2/shelves/1/books/abc:checkouts",
		},
		stream: testStream{
			method: testv1connect.LibraryServiceListCheckoutsProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.ListCheckoutsRequest{
						Name: "shelves/1/books/abc",
					},
				}},
				{out: &testMsgOut{
					msg: &testv1.ListCheckoutsResponse{
						Checkouts: []*testv1.Checkout{
							{
								Id: 123,
								Books: []*testv1.Book{
									{
										Name:   "shelves/1/books/abc",
										Parent: "shelves/1",
									},
									{
										Name:   "shelves/1/books/def",
										Parent: "shelves/1",
									},
								},
							},
						},
					},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: `[
				{
					"id": "123",
					"books": [
						{
							"name": "shelves/1/books/abc", "parent": "shelves/1",
							"createTime": null, "updateTime": null,
							"title": "", "author": "", "description": "",
							"labels": {}
						},
						{
							"name": "shelves/1/books/def", "parent": "shelves/1",
							"createTime": null, "updateTime": null,
							"title": "", "author": "", "description": "",
							"labels": {}
						}
					]
				}
			]`,
		},
	}, {
		name: "GetCheckout-Error",
		input: input{
			method: http.MethodGet,
			path:   "/v2/checkouts/nan",
			body:   nil,
			meta: http.Header{
				"Message": []string{"hello"},
			},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetCheckoutProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetCheckoutRequest{},
					err: connect.NewError(connect.CodeInvalidArgument, ""),
				}},
			},
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: "invalid parameter \"id\": invalid character 'a' in literal null (expecting 'u')",
			},
		},
	}, {
		name: "GetCheckout-QueryBoundByPath",
		input: input{
			method: http.MethodGet,
			path:   "/v2/checkouts/1",
			values: url.Values{"id": []string{"2"}},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceGetCheckoutProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.GetCheckoutRequest{},
					err: connect.NewError(connect.CodeInvalidArgument, ""),
				}},
			},
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: "query parameter \"id\": bound by the path",
			},
		},
	}, {
		name: "ListShelves-DuplicateQuery",
		input: input{
			method: http.MethodGet,
			path:   "/v1/shelves",
			values: url.Values{"page_token": []string{"a", "b"}},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceListShelvesProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.ListShelvesRequest{},
					err: connect.NewError(connect.CodeInvalidArgument, ""),
				}},
			},
		},
		output: output{
			code: http.StatusBadRequest,
			body: &status.Status{
				Code:    int32(connect.CodeInvalidArgument),
				Message: "query parameter \"page_token\": already set",
			},
		},
	}, {
		name: "UpdateBook-NameInPathAndBody",
		input: input{
			method: http.MethodPatch,
			path:   "/v1/shelves/1/books/1",
			body:   &testv1.Book{Name: "shelves/1/books/1", Title: "t"},
		},
		stream: testStream{
			method: testv1connect.LibraryServiceUpdateBookProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.UpdateBookRequest{Book: &testv1.Book{Name: "shelves/1/books/1", Title: "t"}},
				}},
				{out: &testMsgOut{
					msg: &testv1.Book{Name: "shelves/1/books/1", Title: "t"},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &testv1.Book{Name: "shelves/1/books/1", Title: "t"},
		},
	}, {
		name: "Index",
		input: input{
			method: http.MethodGet,
			path:   "/page.html",
		},
		stream: testStream{
			method: testv1connect.ContentServiceIndexProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.IndexRequest{
						Page: "page.html",
					},
				}},
				{out: &testMsgOut{
					msg: &httpbody.HttpBody{
						ContentType: "text/html",
						Data:        []byte("<html>hello</html>"),
					},
				}},
			},
		},
		output: output{
			code:    http.StatusOK,
			rawBody: `<html>hello</html>`,
			meta: http.Header{
				"Content-Type": []string{"text/html"},
			},
		},
	}, {
		name: "Upload",
		input: input{
			method: http.MethodPost,
			path:   "/message.txt:upload",
			body: &httpbody.HttpBody{
				ContentType: "text/plain",
				Data:        []byte("hello"),
			},
		},
		stream: testStream{
			method: testv1connect.ContentServiceUploadProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.UploadRequest{
						Filename: "message.txt",
						File: &httpbody.HttpBody{
							ContentType: "text/plain",
							Data:        []byte("hello"),
						},
					},
				}},
				{out: &testMsgOut{
					msg: &emptypb.Empty{},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			body: &emptypb.Empty{},
		},
	}, {
		name: "Download",
		input: input{
			method: http.MethodGet,
			path:   "/message.txt:download",
		},
		stream: testStream{
			method: testv1connect.ContentServiceDownloadProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.DownloadRequest{
						Filename: "message.txt",
					},
				}},
				{out: &testMsgOut{
					msg: &testv1.DownloadResponse{
						File: &httpbody.HttpBody{
							ContentType: "text/plain",
							Data:        []byte("hello"),
						},
					},
				}},
				{out: &testMsgOut{
					msg: &testv1.DownloadResponse{
						File: &httpbody.HttpBody{
							Data: []byte(" world"),
						},
					},
				}},
			},
		},
		output: output{
			code:    http.StatusOK,
			rawBody: `hello world`,
			meta: http.Header{
				"Content-Type": []string{"text/plain"},
			},
		},
	}, {
		name: "Download-Empty",
		input: input{
			method: http.MethodGet,
			path:   "/message.txt:download",
		},
		stream: testStream{
			method: testv1connect.ContentServiceDownloadProcedure,
			rspHeader: http.Header{
				"Message": []string{"world"},
			},
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.DownloadRequest{
						Filename: "message.txt",
					},
				}},
			},
		},
		output: output{
			code: http.StatusOK,
			meta: http.Header{
				"Message":      []string{"world"},
				"Content-Type": []string{"application/octet-stream"},
			},
		},
	}, {
		name: "DiscardUnknownQueryParams",
		input: input{
			method: http.MethodGet,
			path:   "/message.txt:download?unknownParam=1",
		},
		stream: testStream{
			method: testv1connect.ContentServiceDownloadProcedure,
			msgs: []testMsg{
				{in: &testMsgIn{
					msg: &testv1.DownloadRequest{
						Filename: "message.txt",
					},
				}},
				{out: &testMsgOut{
					msg: &testv1.DownloadResponse{
						File: &httpbody.HttpBody{
							ContentType: "text/plain",
							Data:        []byte("hello"),
						},
					},
				}},
				{out: &testMsgOut{
					msg: &testv1.DownloadResponse{
						File: &httpbody.HttpBody{
							Data: []byte(" world"),
						},
					},
				}},
			},
		},
		output: output{
			code:    http.StatusOK,
			rawBody: `hello world`,
			meta: http.Header{
				"Content-Type": []string{"text/plain"},
			},
		},
	}}

	scripts := &testScripts{}
	server := connect.NewServer()
	for _, serviceName := range []protoreflect.FullName{
		testv1connect.LibraryServiceName,
		testv1connect.ContentServiceName,
	} {
		desc, err := protoregistry.GlobalFiles.FindDescriptorByName(serviceName)
		require.NoError(t, err)
		service, ok := desc.(protoreflect.ServiceDescriptor)
		require.True(t, ok)
		for i := range service.Methods().Len() {
			server.Register(connect.Method{Spec: methodSpec(service.Methods().Get(i)), Handler: scripts.serve})
		}
	}
	mux := http.NewServeMux()
	require.NoError(t, Mount(mux, server, WithDiscardUnknownQueryParams(true)))
	codec := NewJSONCodec(protoregistry.GlobalTypes)

	buildRequest := func(t *testing.T, input input, compress bool) *http.Request {
		t.Helper()
		var contentType string
		var body io.Reader
		if input.body != nil {
			var data []byte
			if msg, ok := input.body.(*httpbody.HttpBody); ok {
				data = msg.GetData()
				contentType = msg.GetContentType()
			} else {
				var buf bytes.Buffer
				require.NoError(t, codec.MarshalWrite(t.Context(), &buf, input.body))
				data = buf.Bytes()
				contentType = "application/" + codec.Name()
			}
			if compress {
				data = gzipBytes(t, data)
			}
			body = bytes.NewReader(data)
		}
		req := httptest.NewRequestWithContext(t.Context(), input.method, input.path, body)
		if input.unknownLength {
			req.ContentLength = -1
		}
		maps.Copy(req.Header, input.meta)
		if compress {
			if body != nil {
				req.Header.Set("Content-Encoding", "gzip")
			}
			req.Header.Set("Accept-Encoding", "gzip")
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		query := req.URL.Query()
		maps.Copy(query, input.values)
		req.URL.RawQuery = query.Encode()
		return req
	}

	for _, compress := range []bool{false, true} {
		name := "identity"
		if compress {
			name = "gzip"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, testCase := range testRequests {
				t.Run(testCase.name, func(t *testing.T) {
					t.Parallel()
					scripts.set(t, testCase.stream)
					defer scripts.del(t)

					req := buildRequest(t, testCase.input, compress)
					req.Header.Set("Test", t.Name())
					rsp := httptest.NewRecorder()
					recovered := serveRecovered(mux, rsp, req)
					recoveredErr, _ := recovered.(error)
					aborted := errors.Is(recoveredErr, http.ErrAbortHandler)
					if !aborted {
						require.Nil(t, recovered, "handler panicked")
					}

					want := testCase.output
					if !assert.Equal(t, want.code, rsp.Code, "status code: %s", rsp.Body.String()) {
						return
					}
					if assert.Equal(t, want.aborted, aborted, "aborted") && aborted {
						return
					}
					for key, vals := range want.meta {
						assert.Equal(t, vals, rsp.Header().Values(key), "header %s", key)
					}
					body := rsp.Body.Bytes()
					if compress && rsp.Code == http.StatusOK && len(body) > 0 {
						assert.Equal(t, "gzip", rsp.Header().Get("Content-Encoding"))
					}
					if rsp.Code != http.StatusOK {
						assert.Empty(t, rsp.Header().Values("Content-Encoding"), "error response Content-Encoding")
					}
					if rsp.Header().Get("Content-Encoding") == "gzip" {
						body = gunzipBytes(t, body)
					}
					if want.body == nil {
						assert.Equal(t, want.rawBody, string(body), "body")
						return
					}
					require.NotEmpty(t, body, "body")
					switch expect := want.body.(type) {
					case proto.Message:
						got := expect.ProtoReflect().New().Interface()
						require.NoError(t, codec.UnmarshalRead(t.Context(), bytes.NewReader(body), got), "unmarshal body")
						assert.Empty(t, cmp.Diff(want.body, got, protocmp.Transform()))
					case string:
						var got, want any
						require.NoError(t, json.Unmarshal(body, &got))
						require.NoError(t, json.Unmarshal(([]byte)(expect), &want))
						assert.Equal(t, want, got)
					default:
						t.Fatalf("unsupported body type: %T", expect)
					}
				})
			}
		})
	}
}

func TestMount_SkipsForeignSchema(t *testing.T) {
	t.Parallel()

	server := connect.NewServer()
	server.Register(connect.Method{
		Spec: connect.Spec{
			StreamType: connect.StreamTypeUnary,
			Schema:     "not-a-method-descriptor",
			Procedure:  "/example.CustomService/Method",
		},
		Handler: func(context.Context, connect.Spec, connect.ServerStream) error { return nil },
	})

	mux := http.NewServeMux()
	require.NoError(t, Mount(mux, server))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/example.CustomService/Method", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestMount_RejectsUnsupportedStreamType(t *testing.T) {
	t.Parallel()

	server := connect.NewServer()
	testv1connect.RegisterContentServiceHandler(server, testv1connect.UnimplementedContentServiceHandler{})

	require.NoError(t, Mount(http.NewServeMux(), server))

	err := Mount(http.NewServeMux(), server, WithRules(&annotations.HttpRule{
		Selector: "vanguard.test.v1.ContentService.Subscribe",
		Pattern:  &annotations.HttpRule_Post{Post: "/subscribe"},
		Body:     "*",
	}))
	require.ErrorContains(t, err, "stream type bidi not supported")

	err = Mount(http.NewServeMux(), server, WithRules(&annotations.HttpRule{
		Selector: "Download",
		Pattern:  &annotations.HttpRule_Get{Get: "/download"},
	}))
	require.ErrorContains(t, err, `selector "Download" is not a fully-qualified method name`)

	err = Mount(http.NewServeMux(), server, WithRules(&annotations.HttpRule{
		Selector: "vanguard.test.v1.ContentService.Download",
		Pattern:  &annotations.HttpRule_Get{Get: "/download/{filename=**}"},
	}))
	require.ErrorContains(t, err, "requires a google.api.HttpBody response body")
}

func TestMount_DefersUnsupportedAnnotatedStream(t *testing.T) {
	t.Parallel()

	streamSpec := methodSpec(methodDesc(t, "vanguard.test.v1.LibraryService.GetBook"))
	streamSpec.StreamType = connect.StreamTypeServer
	unarySpec := methodSpec(methodDesc(t, "vanguard.test.v1.LibraryService.CreateBook"))
	server := connect.NewServer()
	server.Register(connect.Method{Spec: streamSpec, Handler: func(context.Context, connect.Spec, connect.ServerStream) error {
		return errors.New("unreachable")
	}})
	server.Register(connect.Method{Spec: unarySpec, Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		req := &testv1.CreateBookRequest{}
		if err := stream.Receive(req); err != nil {
			return err
		}
		return stream.Send(req.GetBook())
	}})
	mux := http.NewServeMux()
	require.NoError(t, Mount(mux, server))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/shelves/1/books/1", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	got := &status.Status{}
	require.NoError(t, protojson.Unmarshal(rec.Body.Bytes(), got))
	assert.Equal(t, int32(connect.CodeUnimplemented), got.GetCode())
	assert.Contains(t, got.GetMessage(), "requires a google.api.HttpBody response body")

	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/shelves/1/books",
		strings.NewReader(`{"name":"shelves/1/books/1"}`))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestMount_UploadChunks(t *testing.T) {
	t.Parallel()

	var got []*testv1.UploadRequest
	serve := func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		got = nil
		for {
			req := &testv1.UploadRequest{}
			err := stream.Receive(req)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			got = append(got, req)
		}
		return stream.Send(&emptypb.Empty{})
	}
	handler := mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.ContentService.Upload")), serve, WithMaxReadBytes(0))

	payload := bytes.Repeat([]byte("0123456789abcdef"), 5*1024)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/big.bin:upload", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Len(t, got, 3)
	assert.Equal(t, "big.bin", got[0].GetFilename())
	assert.Empty(t, got[1].GetFilename())
	var joined []byte
	for _, msg := range got {
		assert.Equal(t, "application/octet-stream", msg.GetFile().GetContentType())
		joined = append(joined, msg.GetFile().GetData()...)
	}
	assert.Equal(t, payload, joined)

	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/empty.bin:upload", http.NoBody)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Len(t, got, 1)
	assert.Equal(t, "empty.bin", got[0].GetFilename())
	assert.Empty(t, got[0].GetFile().GetData())

	truncated := gzipBytes(t, payload)
	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/truncated.bin:upload",
		bytes.NewReader(truncated[:len(truncated)-8]))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "gzip")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
}

func TestMount_CompressionOptions(t *testing.T) {
	t.Parallel()

	body := `{"title":"tiny"}`
	post := func(handler http.Handler, encoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/shelves/s/books", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	rec := post(bookEchoHandler(t), "zstd")
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
	assert.Equal(t, "gzip", rec.Header().Get("Accept-Encoding"))
	assert.Contains(t, rec.Body.String(), `unknown compression \"zstd\"`)
	assert.Empty(t, rec.Header().Values("Content-Encoding"))

	rec = post(bookEchoHandler(t, WithCompressors()), "")
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Empty(t, rec.Header().Get("Content-Encoding"))
	rec = post(bookEchoHandler(t, WithCompressors()), "gzip")
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
}

func TestMount_ReleasesDecompressor(t *testing.T) {
	t.Parallel()

	compressor := &closeCountingCompressor{Compressor: connectgzip.New()}
	handler := bookEchoHandler(t, WithCompressors(compressor))
	for _, body := range []string{`{"title":"tiny"}`, `{"title":`} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/shelves/s/books",
			bytes.NewReader(gzipBytes(t, []byte(body))))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}
	assert.Equal(t, int32(2), compressor.closes.Load())

	serve := func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		if err := stream.Receive(&testv1.UploadRequest{}); err != nil {
			return err
		}
		return connect.NewError(connect.CodePermissionDenied, "rejected early")
	}
	handler = mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.ContentService.Upload")),
		serve, WithCompressors(compressor))
	payload := bytes.Repeat([]byte("0123456789abcdef"), 3*bodyChunkSize/16)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/file.bin:upload",
		bytes.NewReader(gzipBytes(t, payload)))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, int32(3), compressor.closes.Load())
}

func TestMount_ReleasesDecompressorAfterReceive(t *testing.T) {
	t.Parallel()

	var partial bytes.Buffer
	writer := gzip.NewWriter(&partial)
	_, err := writer.Write([]byte("partial upload"))
	require.NoError(t, err)
	require.NoError(t, writer.Flush())
	body := &blockingReader{data: partial.Bytes(), blocked: make(chan struct{}), unblock: make(chan struct{})}

	compressor := &closeCountingCompressor{Compressor: connectgzip.New()}
	var leaked connect.ServerStream
	received := make(chan error, 1)
	serve := func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		leaked = stream
		go func() { received <- stream.Receive(&testv1.UploadRequest{}) }()
		<-body.blocked
		return connect.NewError(connect.CodePermissionDenied, "rejected early")
	}
	handler := mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.ContentService.Upload")),
		serve, WithCompressors(compressor))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/file.bin:upload", body)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Equal(t, int32(0), compressor.closes.Load())

	close(body.unblock)
	require.Error(t, <-received)
	assert.Equal(t, int32(1), compressor.closes.Load())
	require.Error(t, leaked.Receive(&testv1.UploadRequest{}))
	assert.Equal(t, int32(1), compressor.closes.Load())
	assert.Equal(t, int32(0), compressor.misuse.Load())
}

func TestMount_ReturnsWhileUploadStalls(t *testing.T) {
	t.Parallel()

	stalled := make(chan struct{})
	serve := func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		go func() {
			for stream.Receive(&testv1.UploadRequest{}) == nil {
				select {
				case <-stalled:
				default:
					close(stalled)
				}
			}
		}()
		<-stalled
		return connect.NewError(connect.CodePermissionDenied, "rejected early")
	}
	handler := mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.ContentService.Upload")),
		serve, WithCompressors(connectgzip.New()))
	returned := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		handler.ServeHTTP(responseWriter, request)
		close(returned)
	}))
	t.Cleanup(server.Close)

	var partial bytes.Buffer
	gzipWriter := gzip.NewWriter(&partial)
	_, err := gzipWriter.Write(bytes.Repeat([]byte("x"), 2*bodyChunkSize))
	require.NoError(t, err)
	require.NoError(t, gzipWriter.Flush())
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "POST /file.bin:upload HTTP/1.1\r\nHost: test\r\n"+
		"Content-Type: application/octet-stream\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\n\r\n",
		partial.Len()+1<<20)
	require.NoError(t, err)
	_, err = conn.Write(partial.Bytes())
	require.NoError(t, err)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("handler blocked behind the stalled upload")
	}
}

func TestMount_EarlyReplyOverHTTP1(t *testing.T) {
	t.Parallel()

	reject := func(context.Context, connect.Spec, connect.ServerStream) error {
		return connect.NewError(connect.CodePermissionDenied, "rejected early")
	}
	rejectWhileReading := func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		reading := make(chan struct{})
		go func() {
			close(reading)
			for {
				if err := stream.Receive(&testv1.UploadRequest{}); err != nil {
					return
				}
			}
		}()
		<-reading
		return connect.NewError(connect.CodePermissionDenied, "rejected early")
	}
	for _, testCase := range []struct {
		name  string
		serve connect.ServerFunc
	}{
		{name: "unread", serve: reject},
		{name: "reading", serve: rejectWhileReading},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			handler := mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.ContentService.Upload")), testCase.serve)
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)

			partial := bytes.Repeat([]byte("x"), 3*bodyChunkSize/2)
			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			_, err = fmt.Fprintf(conn, "POST /file.bin:upload HTTP/1.1\r\nHost: test\r\n"+
				"Content-Type: application/octet-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n",
				len(partial), partial)
			require.NoError(t, err)
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			rsp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err, "early reply was not delivered while the upload was incomplete")
			_ = rsp.Body.Close()
			assert.Equal(t, http.StatusForbidden, rsp.StatusCode)
		})
	}
}

func TestMount_AbortsAfterCommit(t *testing.T) {
	t.Parallel()

	server := connect.NewServer()
	server.Register(connect.Method{
		Spec: methodSpec(methodDesc(t, "vanguard.test.v1.LibraryService.GetBook")),
		Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
			if err := stream.Receive(&testv1.GetBookRequest{}); err != nil {
				return err
			}
			if err := stream.Send(&testv1.Book{Name: "shelves/1/books/1"}); err != nil {
				return err
			}
			return connect.NewError(connect.CodeInternal, "late failure")
		},
	}, connect.Method{
		Spec: methodSpec(methodDesc(t, "vanguard.test.v1.ContentService.Download")),
		Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
			if err := stream.Receive(&testv1.DownloadRequest{}); err != nil {
				return err
			}
			if err := stream.Send(&testv1.DownloadResponse{File: &httpbody.HttpBody{Data: []byte("partial")}}); err != nil {
				return err
			}
			return connect.NewError(connect.CodeInternal, "late failure")
		},
	})
	mux := http.NewServeMux()
	require.NoError(t, Mount(mux, server))
	http1 := httptest.NewServer(mux)
	t.Cleanup(http1.Close)
	servers := map[string]*httptest.Server{"http1": http1, "http2": newHTTP2Server(t, mux)}

	for name, srv := range servers {
		for _, path := range []string{"/v1/shelves/1/books/1", "/message.txt:download"} {
			t.Run(name+path, func(t *testing.T) {
				t.Parallel()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
				require.NoError(t, err)
				rsp, err := srv.Client().Do(req)
				if err != nil {
					return
				}
				defer rsp.Body.Close()
				_, err = io.ReadAll(rsp.Body)
				require.Error(t, err, "client must not see a complete response")
			})
		}
	}
}

func TestMount_CallInfoEncoding(t *testing.T) {
	t.Parallel()

	var info connect.CallInfo
	serve := func(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
		got, ok := connect.CallInfoForServerContext(ctx)
		require.True(t, ok)
		info = *got
		req := &testv1.CreateBookRequest{}
		if err := stream.Receive(req); err != nil {
			return err
		}
		return stream.Send(req.GetBook())
	}
	handler := mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.LibraryService.CreateBook")), serve)
	body := []byte(`{"title":"tiny"}`)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/shelves/s/books", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Equal(t, "rest", info.Protocol)
	assert.Equal(t, "json", info.Codec)
	assert.Equal(t, "identity", info.RequestEncoding)
	assert.Equal(t, "identity", info.ResponseEncoding)

	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/shelves/s/books", bytes.NewReader(gzipBytes(t, body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Accept-Encoding", "gzip")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	assert.Equal(t, "gzip", info.RequestEncoding)
	assert.Equal(t, "gzip", info.ResponseEncoding)
}

func TestMount_ErrorCodec(t *testing.T) {
	t.Parallel()

	serve := func(context.Context, connect.Spec, connect.ServerStream) error {
		return connect.NewError(connect.CodeNotFound, "no such book")
	}
	handler := mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.LibraryService.GetBook")), serve,
		WithCodec(newLegacyErrorCodec))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/shelves/s/books/b", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Empty(t, rec.Header().Values("Content-Encoding"))
	assert.JSONEq(t, `{"error":{"code":5,"message":"no such book"}}`, rec.Body.String())

	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/unknown", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Header().Values("Content-Encoding"))
	assert.JSONEq(t, `{"error":{"code":5,"message":"no REST route for /v1/unknown"}}`, rec.Body.String())
}

func TestMount_RequestPattern(t *testing.T) {
	t.Parallel()

	handler := bookEchoHandler(t)
	serve := func(method, path string, body io.Reader) string {
		req := httptest.NewRequestWithContext(t.Context(), method, path, body)
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(httptest.NewRecorder(), req)
		return req.Pattern
	}

	assert.Equal(t, "POST /v1/{parent=shelves/*}/books",
		serve(http.MethodPost, "/v1/shelves/s/books", strings.NewReader(`{"title":"tiny"}`)))
	assert.Equal(t, "/", serve(http.MethodGet, "/v1/shelves/s/books", nil))
	assert.Equal(t, "/", serve(http.MethodGet, "/v1/unknown", nil))
}

func TestMount_MaxReadBytes(t *testing.T) {
	t.Parallel()

	handler := bookEchoHandler(t, WithMaxReadBytes(64))
	body := `{"title":"` + strings.Repeat("a", 4096) + `"}`
	compressed := gzipBytes(t, []byte(body))
	require.Less(t, len(compressed), 64)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/shelves/s/books", bytes.NewReader(compressed))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":8`)
	assert.Contains(t, rec.Body.String(), "request body exceeds 64 bytes")

	handler = bookEchoHandler(t, WithMaxReadBytes(0))
	body = `{"title":"` + strings.Repeat("a", 5*1024*1024) + `"}`
	req = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/shelves/s/books", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String()[:min(200, rec.Body.Len())])
}

type testStream struct {
	method    string
	reqHeader http.Header
	rspHeader http.Header
	msgs      []testMsg
}

type testMsg struct {
	in          *testMsgIn
	out         *testMsgOut
	sendHeaders bool
}

type testMsgIn struct {
	msg proto.Message
	err *connect.Error
}

type testMsgOut struct {
	msg proto.Message
	err error
}

type testScript struct {
	*testing.T
	testStream
}

type testScripts struct {
	scripts sync.Map
}

func (s *testScripts) set(t *testing.T, stream testStream) {
	t.Helper()
	s.scripts.Store(t.Name(), &testScript{T: t, testStream: stream})
}

func (s *testScripts) del(t *testing.T) {
	t.Helper()
	s.scripts.Delete(t.Name())
}

func (s *testScripts) serve(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return errors.New("no CallInfo")
	}
	val, _ := s.scripts.Load(info.RequestHeader().Get("Test"))
	script, ok := val.(*testScript)
	if !ok {
		return fmt.Errorf("no script for %q", info.RequestHeader().Get("Test"))
	}
	if !assert.Equal(script.T, script.method, spec.Procedure) {
		return connect.Errorf(connect.CodeFailedPrecondition, "expected %s, got %s", script.method, spec.Procedure)
	}
	for key, vals := range script.reqHeader {
		assert.Equal(script.T, vals[0], info.RequestHeader().Get(key), "request header %s", key)
	}
	for key, vals := range script.rspHeader {
		info.ResponseHeader().SetValues(key, vals)
	}
	for _, msg := range script.msgs {
		switch {
		case msg.in != nil:
			got := msg.in.msg.ProtoReflect().New().Interface()
			err := stream.Receive(got)
			if msg.in.err != nil {
				assert.Equal(script.T, msg.in.err.Code(), connect.CodeOf(err), "receive error")
				if err == nil {
					err = errors.New("expecting an error receiving message but got none")
				}
				return err
			}
			if err != nil {
				return err
			}
			if diff := cmp.Diff(msg.in.msg, got, protocmp.Transform()); diff != "" {
				assert.Fail(script.T, "message didn't match", diff)
				return fmt.Errorf("message didn't match: %s", diff)
			}
		case msg.sendHeaders:
			if err := stream.SendHeaders(); err != nil {
				return err
			}
		case msg.out != nil && msg.out.err != nil:
			return msg.out.err
		case msg.out != nil:
			if err := stream.Send(msg.out.msg); err != nil {
				return err
			}
		}
	}
	return nil
}

func methodSpec(desc protoreflect.MethodDescriptor) connect.Spec {
	var streamType connect.StreamType
	if desc.IsStreamingClient() {
		streamType |= connect.StreamTypeClient
	}
	if desc.IsStreamingServer() {
		streamType |= connect.StreamTypeServer
	}
	return connect.Spec{
		Procedure:  "/" + string(desc.Parent().FullName()) + "/" + string(desc.Name()),
		Schema:     desc,
		StreamType: streamType,
	}
}

func methodDesc(t *testing.T, name protoreflect.FullName) protoreflect.MethodDescriptor {
	t.Helper()
	desc, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
	require.NoError(t, err)
	methodDesc, ok := desc.(protoreflect.MethodDescriptor)
	require.True(t, ok)
	return methodDesc
}

func mountTestHandler(t *testing.T, spec connect.Spec, serve connect.ServerFunc, opts ...Option) http.Handler {
	t.Helper()
	server := connect.NewServer()
	server.Register(connect.Method{Spec: spec, Handler: serve})
	mux := http.NewServeMux()
	require.NoError(t, Mount(mux, server, opts...))
	return mux
}

func bookEchoHandler(t *testing.T, opts ...Option) http.Handler {
	t.Helper()
	serve := func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
		req := &testv1.CreateBookRequest{}
		if err := stream.Receive(req); err != nil {
			return err
		}
		return stream.Send(req.GetBook())
	}
	return mountTestHandler(t, methodSpec(methodDesc(t, "vanguard.test.v1.LibraryService.CreateBook")), serve, opts...)
}

type legacyErrorCodec struct {
	*JSONCodec
}

type legacyError struct {
	Error struct {
		Code    int32  `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func newLegacyErrorCodec(resolver connectproto.TypeResolver) RESTCodec {
	return legacyErrorCodec{JSONCodec: NewJSONCodec(resolver)}
}

func (c legacyErrorCodec) MarshalWrite(ctx context.Context, writer io.Writer, msg any) error {
	stat, ok := msg.(*status.Status)
	if !ok {
		return c.JSONCodec.MarshalWrite(ctx, writer, msg)
	}
	var body legacyError
	body.Error.Code = stat.GetCode()
	body.Error.Message = stat.GetMessage()
	return json.NewEncoder(writer).Encode(body)
}

func (c legacyErrorCodec) UnmarshalRead(ctx context.Context, reader io.Reader, msg any) error {
	stat, ok := msg.(*status.Status)
	if !ok {
		return c.JSONCodec.UnmarshalRead(ctx, reader, msg)
	}
	var body legacyError
	if err := json.NewDecoder(reader).Decode(&body); err != nil {
		return err
	}
	stat.Code = body.Error.Code
	stat.Message = body.Error.Message
	return nil
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	_, err := writer.Write(data)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return buf.Bytes()
}

func gunzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	out, err := io.ReadAll(reader)
	require.NoError(t, err)
	return out
}

type closeCountingCompressor struct {
	*connectgzip.Compressor

	closes atomic.Int32
	misuse atomic.Int32
}

func (c *closeCountingCompressor) Decompress(src io.Reader) (io.ReadCloser, error) {
	reader, err := c.Compressor.Decompress(src)
	if err != nil {
		return nil, err
	}
	return &closeCountingReader{ReadCloser: reader, compressor: c}, nil
}

type closeCountingReader struct {
	io.ReadCloser

	compressor *closeCountingCompressor
	reading    atomic.Bool
	closed     atomic.Bool
}

func (r *closeCountingReader) Read(data []byte) (int, error) {
	if r.closed.Load() {
		r.compressor.misuse.Add(1)
	}
	r.reading.Store(true)
	defer r.reading.Store(false)
	return r.ReadCloser.Read(data)
}

func (r *closeCountingReader) Close() error {
	if r.reading.Load() || r.closed.Swap(true) {
		r.compressor.misuse.Add(1)
	}
	r.compressor.closes.Add(1)
	return r.ReadCloser.Close()
}

type blockingReader struct {
	data    []byte
	blocked chan struct{}
	unblock chan struct{}
}

func (r *blockingReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	close(r.blocked)
	<-r.unblock
	return 0, io.EOF
}

func serveRecovered(handler http.Handler, responseWriter http.ResponseWriter, request *http.Request) (recovered any) {
	defer func() { recovered = recover() }()
	handler.ServeHTTP(responseWriter, request)
	return nil
}
