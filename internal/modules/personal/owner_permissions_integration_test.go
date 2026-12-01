//go:build personalintegration

package personal_test

import (
	"context"
	"slices"
	"testing"

	authapp "github.com/36Dge/yijie-api/internal/modules/authorization/application"
	perms "github.com/36Dge/yijie-api/internal/modules/authorization/domain"
	authpg "github.com/36Dge/yijie-api/internal/modules/authorization/infrastructure/postgres"
	"github.com/36Dge/yijie-api/internal/modules/personal"
	"github.com/36Dge/yijie-api/internal/platform/authn"
	"github.com/36Dge/yijie-api/internal/platform/personaltest"
	"github.com/google/uuid"
)

func TestPersonalOwnerProductProjection(t *testing.T) {
	ctx := context.Background()
	db := personaltest.Pool(t)
	store := personal.Store{DB: db}
	service := authapp.New(authpg.New(db))
	id := authn.Identity{Issuer: "urn:yijie:test:account", Subject: uuid.NewString()}
	who, _, err := store.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		p, e := service.Project(ctx, who.UserId, who.TenantId)
		if e != nil || !slices.Contains(p.Permissions, perms.StoreRead) || !slices.Contains(p.Permissions, perms.WorkspaceUse) ||
			slices.Contains(p.Permissions, perms.Permission("connector.read")) != want {
			t.Fatal("incorrect personal product projection", e)
		}
	}
	check(true)
	if _, err = db.Exec(ctx, "DELETE FROM role_permissions WHERE tenant_id=$1 AND permission_key='connector.read'", who.TenantId); err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.Open(ctx, id); err != nil {
		t.Fatal(err)
	}
	check(false)
}
