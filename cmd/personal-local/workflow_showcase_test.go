package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/36Dge/yijie-api/internal/modules/workflows/interfaces/editorassets"
)

// Exercise the exact release bundle in the account router without a workflow
// engine, credentials, database connection, Redis or object store.
func TestAccountWorkflowShowcaseBundle(t *testing.T) {
	dir := os.Getenv("YIJIE_TEST_WORKFLOW_EDITOR_DIR")
	if dir == "" {
		t.Skip("supply a built static editor to check the account showcase")
	}
	mux := accountRoutes(nil, nil)
	if err := mountWorkflowShowcase(mux, dir, os.Getenv("YIJIE_TEST_WORKFLOW_EDITOR_SHA256")); err != nil {
		t.Fatal(err)
	}
	get := httptest.NewRecorder()
	mux.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/editor/", nil))
	if get.Code != http.StatusOK || get.Body.Len() == 0 || get.Header().Get("Content-Security-Policy") != editorassets.ContentSecurityPolicy {
		t.Fatal("the account endpoint must serve the reviewed static page with its isolated policy")
	}
	for _, path := range []string{"/v1/workflows", "/v1/workflows/1", "/v1/workflow-local/status"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, httptest.NewRequest(method, path, nil))
			if response.Code != http.StatusNotFound {
				t.Errorf("%s %s unexpectedly exposed a workflow operation: %d", method, path, response.Code)
			}
		}
	}
}
