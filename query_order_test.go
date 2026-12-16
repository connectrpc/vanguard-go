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
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"connectrpc.com/connect"
	testv1 "connectrpc.com/vanguard/internal/gen/vanguard/test/v1"
	"connectrpc.com/vanguard/internal/gen/vanguard/test/v1/testv1connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryParams_LastValueWins(t *testing.T) {
	t.Parallel()
	serveMux := http.NewServeMux()
	serveMux.Handle(testv1connect.NewLibraryServiceHandler(bookIDEchoServer{}))
	transcoder, err := NewTranscoder([]*Service{NewService(testv1connect.LibraryServiceName, serveMux)})
	require.NoError(t, err)
	for range 50 {
		request := httptest.NewRequest(http.MethodPost, "/v1/shelves/1/books?book_id=first&bookId=second", strings.NewReader("{}"))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		transcoder.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.JSONEq(t, `{"name":"second"}`, recorder.Body.String())
	}
}

type bookIDEchoServer struct {
	testv1connect.UnimplementedLibraryServiceHandler
}

func (bookIDEchoServer) CreateBook(_ context.Context, request *connect.Request[testv1.CreateBookRequest]) (*connect.Response[testv1.Book], error) {
	return connect.NewResponse(&testv1.Book{Name: request.Msg.GetBookId()}), nil
}

func TestQueryValues_MatchesParseQuery(t *testing.T) {
	t.Parallel()
	queries := []string{
		"", "a=1", "a=1&b=2", "a=1&a=2&b=3&a=4", "a", "a=", "=1", "&&a=1&&",
		"a=1;b=2", "a=1&b=2;c=3&d=4", "a%3Db=c%26d", "a+b=c+d", "a%20b=c%2Bd",
		"a=%zz&b=2", "%zz=1&b=2", "a=1=2", "a.b.c=x&a.b.c=y", "%E2%9C%93=%E2%9C%93",
	}
	for _, query := range queries {
		got := url.Values{}
		for key, value := range queryValues(query) {
			got[key] = append(got[key], value)
		}
		want, _ := url.ParseQuery(query)
		assert.Equal(t, want, got, "query %q", query)
	}
}
