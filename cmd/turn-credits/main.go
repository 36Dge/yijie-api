// turn-credits is the local API billing worker. Its only consumer is the owning
// Desktop Host over private inherited pipes. EOF is its normal shutdown.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	wire "github.com/36Dge/yijie-api/internal/contracts/turncredits"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/database"
	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
	"github.com/google/uuid"
)

func run() error {
	if os.Getenv("YIJIE_ENV") != "local" || os.Getenv("YIJIE_LOCAL_PROFILE") != "demo_fast" {
		return errors.New("local Demo required")
	}
	scope, err := uuid.Parse(os.Getenv("YIJIE_CREDIT_SCOPE"))
	if err != nil || scope == uuid.Nil {
		return errors.New("invalid scope")
	}
	raw, err := ownedcredential.ReadFile(os.Getenv("YIJIE_CREDIT_DSN_FILE"), 4096)
	if err != nil {
		return err
	}
	dsn := strings.TrimSpace(string(raw))
	target, err := url.Parse(dsn)
	if err != nil || target.Scheme != "postgres" || target.Host != "127.0.0.1:5432" || target.Path != "/yijie_api" {
		return errors.New("invalid local ledger database")
	}
	startup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := database.Open(startup, dsn, 1, 2)
	if err != nil {
		return err
	}
	defer pool.Close()
	ledger, err := turncredits.New(startup, pool, scope)
	if err != nil {
		return err
	}
	worker, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-worker.Done():
				return
			case <-tick.C:
				ctx, cancel := context.WithTimeout(worker, 3*time.Second)
				_ = ledger.ReconcileWeb(ctx)
				cancel()
				ctx, cancel = context.WithTimeout(worker, 3*time.Second)
				_ = ledger.ReconcilePolicy(ctx)
				cancel()
			}
		}
	}()
	input := bufio.NewScanner(os.Stdin)
	input.Buffer(make([]byte, 4096), 64<<10)
	out := json.NewEncoder(os.Stdout)
	for input.Scan() {
		var req wire.CreditRequest
		var reply wire.CreditReply
		dec := json.NewDecoder(bytes.NewReader(input.Bytes()))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) == nil && dec.Decode(&struct{}{}) == io.EOF && (req.Event != nil) != (req.Query != nil) {
			ctx, done := context.WithTimeout(context.Background(), 4*time.Second)
			if req.Event != nil {
				e := ledger.Apply(ctx, *req.Event)
				reply.Ok = e == nil
				if turncredits.NeedsReview(e) {
					review := true
					reply.Review = &review
				}
			} else if req.Query.PendingAfter != nil {
				if req.Query.Turn == "" {
					ops, err := ledger.PendingOperations(ctx, *req.Query.PendingAfter)
					if err == nil {
						reply.Ok, reply.Pending = true, &ops
					}
				}
			} else {
				v, e := ledger.View(ctx, req.Query.Turn)
				if e == nil {
					reply.Ok = true
					reply.View = &v
				}
			}
			done()
		}
		if err := out.Encode(reply); err != nil {
			return err
		}
	}
	return input.Err()
}
func main() {
	if run() != nil {
		fmt.Fprintln(os.Stderr, "local credit ledger unavailable")
		os.Exit(1)
	}
}
