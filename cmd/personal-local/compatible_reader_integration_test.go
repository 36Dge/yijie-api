//go:build personalintegration

package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed testdata/compatible-reader/main.go
var previousAccountConsumer []byte

func verifyCompatibleAccountReader(t *testing.T, db *pgxpool.Pool, owner accounts.PersonalWorkspace, send uuid.UUID, balance accounts.CreditSnapshot) {
	t.Helper()
	const previousAPI = "d14c311c123cdc09c440b261f6af6aaf0021fb55"
	var schema string
	if err := db.QueryRow(context.Background(), "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	sources := filepath.Join(root, "previous")
	archive := filepath.Join(root, "source.tar")
	if err := os.Mkdir(sources, 0700); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("git", "-C", "../..", "archive", "--format=tar", "--output", archive, previousAPI).Run(); err != nil {
		t.Fatal("export compatible source", err)
	}
	if err := exec.Command("tar", "-xf", archive, "-C", sources).Run(); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(sources, "cmd", "feat179-compat-reader")
	if err := os.MkdirAll(program, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(program, "main.go"), previousAccountConsumer, 0600); err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]any{"Schema": schema, "User": owner.UserId, "Tenant": owner.TenantId, "Send": send, "Balance": balance.BalanceHundredths, "Revision": balance.Revision})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", "-mod=readonly", "./cmd/feat179-compat-reader")
	cmd.Dir = sources
	cmd.Stdin = bytes.NewReader(input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("previous account release could not read the recovered workspace: %v %s", err, out)
	}
	t.Log("compatible account release read the adjusted balance, imported postings and post-cutover admitted task")
}
