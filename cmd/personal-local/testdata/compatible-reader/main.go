// This small consumer is compiled against the previous compatible account API.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"regexp"

	"github.com/36Dge/yijie-api/internal/modules/personal"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
)

func read() error {
	var input struct {
		Schema             string
		User, Tenant, Send uuid.UUID
		Balance, Revision  int64
	}
	if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
		return err
	}
	if !regexp.MustCompile("^feat179_rehearsal_[0-9a-f]{32}$").MatchString(input.Schema) {
		return errors.New("expected rehearsal database")
	}
	env, err := pl.Load()
	if err != nil {
		return err
	}
	dsn, err := url.Parse(env.DSN)
	if err != nil {
		return err
	}
	q := dsn.Query()
	q.Set("search_path", input.Schema)
	dsn.RawQuery = q.Encode()
	ctx := context.Background()
	db, err := personal.DedicatedPool(ctx, dsn.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var schema string
	if err = db.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil || schema != input.Schema {
		return errors.New("unexpected reader schema")
	}
	store := personal.Store{DB: db}
	wallet, err := store.Credits(ctx, input.User, input.Tenant, nil)
	if err != nil || wallet.BalanceHundredths != input.Balance || wallet.Revision != input.Revision {
		return errors.New("previous account reader lost new wallet state")
	}
	original, err := store.Postings(ctx, input.User, input.Tenant, "imported", 20, "")
	if err != nil || len(original.Items) == 0 {
		return errors.New("archived postings unavailable")
	}
	task, err := store.ReadSend(ctx, input.User, input.Tenant, input.Send)
	if err != nil || task.SendId != input.Send {
		return errors.New("post-cutover task unavailable")
	}
	return nil
}
func main() {
	if read() != nil {
		os.Exit(1)
	}
}
