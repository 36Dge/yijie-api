package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	web "github.com/36Dge/yijie-api/internal/contracts/builtinweb"
	accounts "github.com/36Dge/yijie-api/internal/contracts/personalaccounts"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/modules/turncredits"
	"github.com/36Dge/yijie-api/internal/platform/ownedcredential"
	pl "github.com/36Dge/yijie-api/internal/platform/personallocal"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var cutoverFiles = []string{"binding.json", "experts.json", "native-assets.json", "preferences.json", "skills.json", "workflows.json"}

type cutoverBinding struct {
	Run, Login, Decision, User, Tenant uuid.UUID
	Source                             string
	Journal                            string `json:"source_journal"`
	Facts                              string `json:"source_facts"`
}
type cutoverStamp struct {
	Run      uuid.UUID         `json:"run"`
	User     uuid.UUID         `json:"user"`
	Tenant   uuid.UUID         `json:"tenant"`
	Manifest string            `json:"manifest"`
	Files    map[string]string `json:"files"`
}

func readCutoverFiles(dir string) (map[string][]byte, map[string]string, string, error) {
	data := map[string][]byte{}
	hashes := map[string]string{}
	sum := sha256.New()
	names := append([]string(nil), cutoverFiles...)
	sort.Strings(names)
	for _, name := range names {
		b, e := ownedcredential.ReadFile(filepath.Join(dir, name), 96<<20)
		if e != nil {
			return nil, nil, "", e
		}
		if !json.Valid(b) {
			return nil, nil, "", personal.ErrInvalid
		}
		d := sha256.Sum256(b)
		hash := hex.EncodeToString(d[:])
		data[name], hashes[name] = b, hash
		io.WriteString(sum, name+"\x00"+hash+"\n")
	}
	return data, hashes, hex.EncodeToString(sum.Sum(nil)), nil
}
func existingStamp(dir, name string, expected any) error {
	b, err := ownedcredential.ReadFile(filepath.Join(dir, name), 1<<20)
	if err != nil {
		return err
	}
	var a, c any
	raw, err := json.Marshal(expected)
	if err != nil || json.Unmarshal(b, &a) != nil || json.Unmarshal(raw, &c) != nil {
		return personal.ErrInvalid
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(c)
	if !bytes.Equal(x, y) {
		return personal.ErrConflict
	}
	return nil
}
func recordOnce(dir, name string, expected any) error {
	// A directory lock and same-directory rename give readers a complete, single-link
	// receipt, including when a publisher stops between writing and recording it.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if _, e := os.Lstat(filepath.Join(dir, name)); e == nil {
		if err = existingStamp(dir, name, expected); err != nil {
			return err
		}
		return d.Sync()
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	data, err := json.Marshal(expected)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".receipt-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if _, err = temp.Write(data); err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(temp.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	return d.Sync()
}
func validateAssetReceipt(raw []byte, stamp cutoverStamp, files map[string][]byte) error {
	var receipt struct {
		Run, User, Tenant        uuid.UUID
		Manifest                 string
		Skills, Experts, Enabled int
		Mapping                  map[string]string `json:"skill_mapping"`
		Connectors               [][]json.RawMessage
	}
	var skills []struct {
		ID        string
		Installed bool
	}
	var experts []struct{ ID string }
	var native struct {
		Connectors []struct {
			Service  string `json:"service"`
			Source   string `json:"source_installation"`
			Requires bool   `json:"requires_reauthorization"`
			Desired  bool   `json:"desired_enabled"`
		}
	}
	if json.Unmarshal(raw, &receipt) != nil || json.Unmarshal(files["skills.json"], &skills) != nil || json.Unmarshal(files["experts.json"], &experts) != nil || json.Unmarshal(files["native-assets.json"], &native) != nil {
		return personal.ErrInvalid
	}
	var installed int
	for _, s := range skills {
		if s.Installed {
			installed++
		}
		if receipt.Mapping[s.ID] == "" {
			return personal.ErrConflict
		}
	}
	if receipt.Run != stamp.Run || receipt.User != stamp.User || receipt.Tenant != stamp.Tenant || receipt.Manifest != stamp.Manifest || receipt.Skills != installed || receipt.Experts != len(experts) || len(receipt.Mapping) != len(skills) || len(receipt.Connectors) != len(native.Connectors) || receipt.Enabled < 0 || receipt.Enabled > installed {
		return personal.ErrConflict
	}
	remaining := make(map[string][2]bool)
	for _, c := range native.Connectors {
		remaining[c.Source] = [2]bool{c.Requires && c.Service != web.RetiredServiceID, c.Desired}
	}
	targets := map[uuid.UUID]bool{}
	for _, c := range receipt.Connectors {
		var src string
		var dst uuid.UUID
		var needs, desired bool
		if len(c) != 4 || json.Unmarshal(c[0], &src) != nil || json.Unmarshal(c[1], &dst) != nil || json.Unmarshal(c[2], &needs) != nil || json.Unmarshal(c[3], &desired) != nil || dst == uuid.Nil || targets[dst] {
			return personal.ErrInvalid
		}
		if flags, ok := remaining[src]; !ok || flags != [2]bool{needs, desired} {
			return personal.ErrConflict
		}
		targets[dst] = true
		delete(remaining, src)
	}
	if len(remaining) != 0 {
		return personal.ErrConflict
	}
	return nil
}

func waitForSourceRetirement(ctx context.Context, dir string, stamp cutoverStamp) error {
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, staged := os.Stat(filepath.Join(dir, "staged.json"))
		_, retired := os.Stat(filepath.Join(dir, "source-retired.json"))
		if staged == nil && retired == nil {
			break
		}
		if staged != nil && !errors.Is(staged, os.ErrNotExist) {
			return staged
		}
		if retired != nil && !errors.Is(retired, os.ErrNotExist) {
			return retired
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	if err := existingStamp(dir, "staged.json", stamp); err != nil {
		return err
	}
	if err := existingStamp(dir, "source-retired.json", map[string]any{"run": stamp.Run, "retired": true}); err != nil {
		return err
	}

	return nil
}

// The publication transaction precedes its filesystem acknowledgement. If it
// already committed, recover the original amounts even after a later expense.
func restorePublishedReceipt(ctx context.Context, pool *pgxpool.Pool, dir string, stamp cutoverStamp, binding cutoverBinding) (bool, error) {
	var before, net, revision, posted, sum int64
	var native json.RawMessage
	err := pool.QueryRow(ctx, `SELECT i.target_before,i.source_net,i.published_revision,p.delta,
        (SELECT sum(delta) FROM demo_credit_postings WHERE scope=i.target_scope AND revision<=i.published_revision),
        c.component_receipt FROM personal_daily_cutovers c
        JOIN personal_credit_imports i USING(source_scope,source_key,user_id,tenant_id)
        JOIN demo_credit_postings p ON p.scope=i.target_scope AND p.revision=i.published_revision
        WHERE c.run=$1 AND c.manifest=$2 AND c.user_id=$3 AND c.tenant_id=$4 AND c.source_key=decode($5,'hex') AND c.stage='published'`,
		stamp.Run, stamp.Manifest, stamp.User, stamp.Tenant, binding.Source).Scan(&before, &net, &revision, &posted, &sum, &native)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if net != posted || before+net != sum {
		return false, personal.ErrConflict
	}
	if err = existingStamp(dir, "native-ready.json", native); err != nil {
		return false, err
	}
	proof := map[string]any{"run": stamp.Run, "manifest": stamp.Manifest, "before": before, "delta": net, "after": sum, "revision": revision}
	return true, recordOnce(dir, "published.json", proof)
}

func realCutover(ctx context.Context, env pl.Environment, action, rawRun string) error {
	run, err := uuid.Parse(rawRun)
	if err != nil || run == uuid.Nil || run.String() != rawRun {
		return personal.ErrInvalid
	}
	dir := filepath.Join(env.Home, "migrations", run.String())
	if actual, e := filepath.EvalSymlinks(dir); e != nil || actual != dir {
		return personal.ErrDenied
	}
	files, hashes, manifest, err := readCutoverFiles(dir)
	if err != nil {
		return err
	}
	var binding cutoverBinding
	if json.Unmarshal(files["binding.json"], &binding) != nil || binding.Run != run || binding.User == uuid.Nil || binding.Tenant == uuid.Nil {
		return personal.ErrInvalid
	}
	stamp := cutoverStamp{run, binding.User, binding.Tenant, manifest, hashes}
	if err = existingStamp(dir, "owner-approval.json", stamp); err != nil {
		return err
	}
	pool, err := personal.DedicatedPool(ctx, env.DSN)
	if err != nil {
		return err
	}
	defer pool.Close()
	receiver, err := verifiedReceiver(ctx, pool, env, binding.Login, binding.Decision)
	if err != nil {
		return err
	}
	var who accounts.PersonalWorkspace
	err = pool.QueryRow(ctx, `SELECT w.user_id,w.tenant_id FROM personal_workspaces w JOIN user_identities i ON i.user_id=w.user_id
  WHERE i.issuer=$1 AND i.subject=$2`, receiver.Issuer, receiver.Subject).Scan(&who.UserId, &who.TenantId)
	if err != nil || who.UserId != binding.User || who.TenantId != binding.Tenant {
		return personal.ErrDenied
	}
	if action == "publish-cutover" {
		if err = waitForSourceRetirement(ctx, dir, stamp); err != nil {
			return err
		}
		if found, e := restorePublishedReceipt(ctx, pool, dir, stamp, binding); found || e != nil {
			return e
		}
	}
	src, scope, err := dailyCreditSource(ctx)
	if err != nil {
		return err
	}
	defer src.Close()
	var snap turncredits.ArchiveSnapshot
	err = pgx.BeginTxFunc(ctx, src, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var fenced bool
		if e := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM feat179_source_retirements WHERE scope=$1 AND run=$2 AND manifest=$3)", scope, run, manifest).Scan(&fenced); e != nil || !fenced {
			return personal.ErrDenied
		}
		var e error
		snap, e = turncredits.ObserveArchive(ctx, tx, scope)
		return e
	})
	if err != nil {
		return err
	}
	j, e1 := hex.DecodeString(binding.Journal)
	f, e2 := hex.DecodeString(binding.Facts)
	sourceDigest := sha256.Sum256(append(j, f...))
	if e1 != nil || e2 != nil || len(j) != 32 || len(f) != 32 || binding.Source != hex.EncodeToString(snap.SourceKey) || !bytes.Equal(sourceDigest[:], snap.Digest) {
		return personal.ErrConflict
	}
	grant := personal.OperatorCutover{Run: run, Owner: who, SourceKey: snap.SourceKey, Manifest: manifest}
	var archive json.RawMessage
	if action == "stage-cutover" {
		archive = files["workflows.json"]
	} else {
		for {
			p := filepath.Join(dir, "native-ready.json")
			if _, e := os.Lstat(p); e == nil {
				grant.Receipt, err = ownedcredential.ReadFile(p, 1<<20)
				if err != nil {
					return err
				}
				break
			} else if !errors.Is(e, os.ErrNotExist) {
				return e
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		if err = validateAssetReceipt(grant.Receipt, stamp, files); err != nil {
			return err
		}
	}
	migration, err := (personal.LedgerRehearsal{Source: src, SourceScope: scope, Destination: personal.Store{DB: pool}}).AuthorizedCutover(ctx, grant, archive)
	if err != nil {
		return err
	}
	if action == "stage-cutover" {
		_, err = migration.Stage(ctx, who, run)
		if err != nil {
			return err
		}
		return recordOnce(dir, "staged.json", stamp)
	}
	result, err := migration.Publish(ctx, who, run)
	if err != nil {
		return err
	}
	if result.TargetBefore == nil || result.PublishedRevision == nil {
		return personal.ErrConflict
	}
	proof := map[string]any{"run": run, "manifest": manifest, "before": *result.TargetBefore, "delta": result.Net, "after": *result.TargetBefore + result.Net, "revision": *result.PublishedRevision}
	return recordOnce(dir, "published.json", proof)
}
