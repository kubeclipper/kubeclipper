/*
 *
 *  * Copyright 2024 KubeClipper Authors.
 *  *
 *  * Licensed under the Apache License, Version 2.0 (the "License");
 *  * you may not use this file except in compliance with the License.
 *  * You may obtain a copy of the License at
 *  *
 *  *     http://www.apache.org/licenses/LICENSE-2.0
 *  *
 *  * Unless required by applicable law or agreed to in writing, software
 *  * distributed under the License is distributed on an "AS IS" BASIS,
 *  * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *  * See the License for the specific language governing permissions and
 *  * limitations under the License.
 *
 */

package kc

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/kubeclipper/kubeclipper/pkg/query"
)

func TestQueries_ToRawQuery(t *testing.T) {
	q := query.New()
	q.LabelSelector = "a=b"
	q.FieldSelector = "metadata.name=demo"
	q.Watch = true
	q.FuzzySearch = map[string]string{
		"name": "demo",
	}
	kcq := Queries(*q)
	rawQuery := kcq.ToRawQuery()
	got := rawQuery.Encode()

	target := make(url.Values)
	target.Set("paging", "limit=-1,page=0")
	target.Set("watch", "true")
	target.Set("fieldSelector", "metadata.name=demo")
	target.Set("labelSelector", "a=b")
	target.Set("fuzzy", "name~demo")
	want := target.Encode()

	if got != want {
		t.Fatalf("want:%s got:%s\n", want, got)
	}
}

func TestClientMethods(t *testing.T) {
	ctx := t.Context()
	const path = "/nodes"
	for _, tc := range []struct {
		name, method string
		call         func(*Client) (serverResponse, error)
	}{
		{"head", http.MethodHead, func(c *Client) (serverResponse, error) { return c.head(ctx, path, nil, nil) }},
		{"get", http.MethodGet, func(c *Client) (serverResponse, error) { return c.get(ctx, path, nil, nil) }},
		{"patch", http.MethodPatch, func(c *Client) (serverResponse, error) { return c.patch(ctx, path, nil, nil, nil) }},
		{"post", http.MethodPost, func(c *Client) (serverResponse, error) { return c.post(ctx, path, nil, nil, nil) }},
		{"postRaw", http.MethodPost, func(c *Client) (serverResponse, error) { return c.postRaw(ctx, path, nil, nil, nil) }},
		{"put", http.MethodPut, func(c *Client) (serverResponse, error) { return c.put(ctx, path, nil, nil, nil) }},
		{"putRaw", http.MethodPut, func(c *Client) (serverResponse, error) { return c.putRaw(ctx, path, nil, nil, nil) }},
		{"delete", http.MethodDelete, func(c *Client) (serverResponse, error) { return c.delete(ctx, path, nil, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != tc.method || r.URL.Path != path {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(http.StatusOK)
			}))
			c := &Client{client: server.Client(), scheme: defaultHTTPScheme, host: server.Listener.Addr().String()}
			resp, err := tc.call(c)
			ensureReaderClosed(resp)
			server.Close()
			if err != nil || resp.statusCode != http.StatusOK {
				t.Fatalf("status %d, error %v", resp.statusCode, err)
			}
			resp, err = tc.call(c)
			ensureReaderClosed(resp)
			if err == nil {
				t.Fatal("expected a connection error after shutdown")
			}
		})
	}
}

func TestClient_buildRequest(t *testing.T) {
	c := &Client{host: "localhost", scheme: defaultHTTPScheme}
	req, err := c.buildRequest(http.MethodGet, "/nodes", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "http://localhost/nodes" {
		t.Fatalf("unexpected URL %s", req.URL)
	}
	if _, err = c.buildRequest("A new method", "", nil, nil); err == nil {
		t.Fatal("accepted invalid HTTP method")
	}
}
