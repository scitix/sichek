/*
Copyright 2024 The Scitix Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package k8s

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type requestCounts struct {
	mu  sync.Mutex
	get int
	put int
}

func (c *requestCounts) incGet() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.get++
}

func (c *requestCounts) incPut() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.put++
}

func (c *requestCounts) snapshot() (get, put int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.get, c.put
}

// newFakeAPIClient spins up an httptest server that serves a single Node and
// counts every GET/PUT the real client-go client issues against it.
func newFakeAPIClient(t *testing.T, node *v1.Node, counts *requestCounts) *K8sClient {
	t.Helper()

	var mu sync.Mutex
	store := map[string]*v1.Node{node.Name: node.DeepCopy()}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/nodes/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/v1/nodes/")
		w.Header().Set("Content-Type", "application/json")

		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			counts.incGet()
			n, ok := store[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(&metav1.Status{
					Status: metav1.StatusFailure,
					Reason: metav1.StatusReasonNotFound,
					Code:   http.StatusNotFound,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(n)
		case http.MethodPut:
			counts.incPut()
			var n v1.Node
			if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			store[name] = &n
			_ = json.NewEncoder(w).Encode(&n)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cli, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	return &K8sClient{client: cli}
}

func testNode(name string, annotations map[string]string) *v1.Node {
	return &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}}
}

// UpdateNodeAnnotation must reuse the Node the caller already read: exactly one
// GET (from GetCurrNode) and one PUT for a changed annotation.
func TestUpdateNodeAnnotationReusesReadNode(t *testing.T) {
	host, err := os.Hostname()
	require.NoError(t, err)

	counts := &requestCounts{}
	c := newFakeAPIClient(t, testNode(host, map[string]string{"scitix.ai/sichek": "old"}), counts)

	ctx := context.Background()
	node, err := c.GetCurrNode(ctx)
	require.NoError(t, err)

	err = c.UpdateNodeAnnotation(ctx, node, map[string]string{"scitix.ai/sichek": "new"})
	require.NoError(t, err)

	get, put := counts.snapshot()
	assert.Equal(t, 1, get, "UpdateNodeAnnotation must not issue a second GET")
	assert.Equal(t, 1, put, "changed annotation should be written once")
}

// An annotation that did not change must not be written back.
func TestUpdateNodeAnnotationSkipsUnchanged(t *testing.T) {
	host, err := os.Hostname()
	require.NoError(t, err)

	counts := &requestCounts{}
	c := newFakeAPIClient(t, testNode(host, map[string]string{"scitix.ai/sichek": "same"}), counts)

	ctx := context.Background()
	node, err := c.GetCurrNode(ctx)
	require.NoError(t, err)

	err = c.UpdateNodeAnnotation(ctx, node, map[string]string{"scitix.ai/sichek": "same"})
	require.NoError(t, err)

	get, put := counts.snapshot()
	assert.Equal(t, 1, get, "UpdateNodeAnnotation must not issue a second GET")
	assert.Equal(t, 0, put, "unchanged annotation must not trigger a PUT")
}

func TestUpdateNodeAnnotationNilNode(t *testing.T) {
	c := &K8sClient{}
	err := c.UpdateNodeAnnotation(context.Background(), nil, map[string]string{"scitix.ai/sichek": "x"})
	assert.Error(t, err)
}
