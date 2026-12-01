//go:build personalintegration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	wf "github.com/36Dge/yijie-api/internal/contracts/workflowlocal"
	identities "github.com/36Dge/yijie-api/internal/modules/identity/application"
	idpg "github.com/36Dge/yijie-api/internal/modules/identity/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/workflows/infrastructure/coze"
	"github.com/36Dge/yijie-api/internal/modules/workflows/testfixture"
	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

// This explicit test uses the personal Coze runtime, two new test subjects and
// only the normal text-concatenation engine. It never contacts an external model.
func TestAccountWorkflowEngine(t *testing.T) {
	if os.Getenv("YIJIE_ACCOUNT_WORKFLOW_QUALIFICATION") != "local-text" {
		t.Skip("requires the dedicated local Coze service")
	}
	db := personaltest.Pool(t)
	verifier, issue := componentIdentity(t)
	store := personal.Store{DB: db}
	api := personal.API{Store: store, Tokens: verifier, Users: identities.New(idpg.New(db))}
	cred, err := ownedcredential.Read(filepath.Join(os.Getenv("YIJIE_PERSONAL_HOME"), "workflows", "private", "k-ac.json"))
	if err != nil {
		t.Fatal(err)
	}
	engine := coze.New("http://127.0.0.1:19448", cred.Token, cred.RunEpoch)
	defer engine.Close()
	mux := http.NewServeMux()
	api.Register(mux)
	routes := api.WorkflowRoutes(engine, cred.RunEpoch)
	mux.Handle("/v1/workflows", routes)
	mux.Handle("/v1/workflows/", routes)
	mux.Handle("/v1/workflow-local/", routes)
	server := httptest.NewServer(mux)
	defer server.Close()
	type member struct {
		token string
		ws    accounts.PersonalWorkspace
	}
	req := func(owner member, method, path, lease string, body, out any, want int) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		r, err := http.NewRequest(method, server.URL+path, &buf)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+owner.token)
		r.Header.Set("X-Yijie-Run-Epoch", cred.RunEpoch)
		r.Header.Set("X-Yijie-Workflow-Metadata", "description-v1")
		if lease != "" {
			r.Header.Set("X-Yijie-Editor-Session", lease)
		}
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		if owner.ws.TenantId != uuid.Nil {
			r.Header.Set("X-Yijie-Tenant-ID", owner.ws.TenantId.String())
		}
		res, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != want {
			var reason struct{ Code string }
			_ = json.NewDecoder(res.Body).Decode(&reason)
			t.Fatalf("%s %s: HTTP %d (%s), want %d", method, path, res.StatusCode, reason.Code, want)
		}
		if out != nil {
			if err = json.NewDecoder(res.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
	}
	a, b := member{token: issue()}, member{token: issue()}
	for _, who := range []*member{&a, &b} {
		req(*who, "POST", "/v1/me/personal-workspace", "", nil, &who.ws, 201)
	}
	create := wf.CreateRequest{Name: "个人文本流程验收", OperationId: uuid.NewString()}
	var first, second wf.Workflow
	req(a, "POST", "/v1/workflows", "", create, &first, 201)
	req(b, "POST", "/v1/workflows", "", create, &second, 201)
	if first.WorkflowId == second.WorkflowId {
		t.Fatal("independent creates shared a workflow")
	}
	base := "/v1/workflows/" + first.WorkflowId
	req(b, "GET", base, "", nil, nil, 404)
	var list wf.WorkflowList
	req(b, "GET", "/v1/workflows", "", nil, &list, 200)
	if len(list.Items) != 1 || list.Items[0].WorkflowId != second.WorkflowId {
		t.Fatal("list did not respect personal scope")
	}
	var lease wf.EditorSessionSecret
	req(a, "POST", "/v1/workflow-local/editor-sessions", "", wf.EditorOpenRequest{WorkflowId: first.WorkflowId}, &lease, 201)
	var bootstrap wf.Bootstrap
	req(a, "GET", base+"/bootstrap", lease.Secret, nil, &bootstrap, 200)
	if bootstrap.Principal.OwnerId != a.ws.UserId.String() || bootstrap.Principal.TenantId != a.ws.TenantId.String() {
		t.Fatal("editor scope mismatch")
	}
	req(a, "PUT", base, lease.Secret, wf.SaveRequest{Name: first.Name, Canvas: testfixture.TextCanvas("已处理"), ExpectedRevision: first.Revision, OperationId: uuid.NewString()}, &first, 200)
	finish := func(run wf.Run) wf.Run {
		limit := time.Now().Add(30 * time.Second)
		for !run.Terminal && time.Now().Before(limit) {
			time.Sleep(200 * time.Millisecond)
			req(a, "GET", base+"/runs/"+run.RunId, "", nil, &run, 200)
		}
		if !run.Terminal || run.Output == nil || *run.Output != "已处理普通输入" {
			t.Fatal("workflow did not return the expected text")
		}
		return run
	}
	var test, release wf.Run
	input := wf.TextInput{Input: "普通输入"}
	req(a, "POST", base+"/test-runs", lease.Secret, wf.TestRequest{ExpectedRevision: first.Revision, Input: input, OperationId: uuid.NewString()}, &test, 202)
	test = finish(test)
	pub := wf.PublishRequest{ExpectedRevision: first.Revision, SuccessfulTestRunId: test.RunId, OperationId: uuid.NewString()}
	req(a, "POST", base+"/versions", lease.Secret, pub, &first, 200)
	if first.PublishedVersion == nil {
		t.Fatal("missing published version")
	}
	req(a, "POST", base+"/runs", "", wf.RunRequest{Version: *first.PublishedVersion, Input: input, OperationId: uuid.NewString()}, &release, 202)
	finish(release)
	if _, err := db.Exec(context.Background(), "DELETE FROM role_permissions WHERE tenant_id=$1 AND permission_key='workspace.use'", b.ws.TenantId); err != nil {
		t.Fatal(err)
	}
	req(b, "GET", "/v1/workflows", "", nil, nil, 401)
	req(a, "DELETE", base, "", wf.DeleteRequest{ExpectedRevision: first.Revision}, nil, 200)
}
