package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"

	identities "github.com/36Dge/yijie-api/internal/modules/identity/application"
	idpg "github.com/36Dge/yijie-api/internal/modules/identity/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/workflows/infrastructure/coze"
	"github.com/36Dge/yijie-api/internal/modules/workflows/interfaces/editorassets"
	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
	"github.com/jackc/pgx/v5/pgxpool"
)

func mountPersonalWorkflows(mux *http.ServeMux, pool *pgxpool.Pool, verifier personal.Verifier, home string) (func(), error) {
	credential, err := ownedcredential.Read(filepath.Join(home, "workflows", "private", "k-ac.json"))
	if err != nil {
		return nil, errors.New("personal workflow credentials unavailable")
	}
	bundle, err := editorassets.Load(os.Getenv("YIJIE_PERSONAL_WORKFLOW_EDITOR_DIR"), os.Getenv("YIJIE_PERSONAL_WORKFLOW_EDITOR_SHA256"))
	if err != nil {
		return nil, err
	}
	client := coze.New("http://127.0.0.1:19448", credential.Token, credential.RunEpoch)
	routes := (personal.API{Store: personal.Store{DB: pool}, Tokens: verifier, Users: identities.New(idpg.New(pool))}).WorkflowRoutes(client, credential.RunEpoch)
	mux.Handle("/editor/", bundle)
	mux.Handle("/v1/workflows", routes)
	mux.Handle("/v1/workflows/", routes)
	mux.Handle("/v1/workflow-local/", routes)
	return client.Close, nil
}
