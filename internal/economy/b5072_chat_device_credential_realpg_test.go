package economy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/talyvor/lens/internal/dbmigrate"
	"github.com/talyvor/lens/migrations"
)

// B50.72 — devices already sharing a credential before the unique index are found by its migration: the oldest keeps
// it, each later one is revoked and marked, its unclaimed key packages go and its person's list version moves; then a
// new device with that credential is refused.
func TestB5072_MigrationFindsDevicesAlreadySharingACredential(t *testing.T) {
	admin := os.Getenv("LENS_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("LENS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("lens_b5072_%d", time.Now().UnixNano())
	ac, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = ac.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = ac.Close(context.Background())
	})
	if _, err := ac.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(admin)
	u.Path = "/" + name
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	before := fstest.MapFS{}
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() < "2612111936c" {
			b, _ := fs.ReadFile(migrations.FS, e.Name())
			before[e.Name()] = &fstest.MapFile{Data: b}
		}
	}
	if _, err := dbmigrate.Run(ctx, conn, before); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO chat_devices (id, user_id, workspace_id, ciphersuite, signature_key, credential, approved_with, added_at) VALUES
		('cdev_ada', 'user-ada', 'ws-b5072', 1, '\x01', '\x0001037a6564', 'passkey', now() - interval '2 days'),
		('cdev_bob', 'user-bob', 'ws-b5072', 1, '\x02', '\x0001037a6564', 'passkey', now() - interval '1 day'),
		('cdev_cy',  'user-cy',  'ws-b5072', 1, '\x03', '\x00010263790a', 'passkey', now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO chat_key_packages (device_id, workspace_id, key_package, not_after)
		VALUES ('cdev_bob', 'ws-b5072', '\x00', now() + interval '1 day')`); err != nil {
		t.Fatal(err)
	}
	if _, err := dbmigrate.Run(ctx, conn, migrations.FS); err != nil {
		t.Fatal(err)
	}

	for _, want := range []struct {
		id              string
		revoked, shared bool
	}{{"cdev_ada", false, false}, {"cdev_bob", true, true}, {"cdev_cy", false, false}} {
		var revoked, shared bool
		if err := conn.QueryRow(ctx, `SELECT revoked_at IS NOT NULL, credential_shared_before FROM chat_devices WHERE id = $1`,
			want.id).Scan(&revoked, &shared); err != nil || revoked != want.revoked || shared != want.shared {
			t.Fatalf("%s: revoked %v, marked %v, %v; want %v %v", want.id, revoked, shared, err, want.revoked, want.shared)
		}
	}
	var packages int
	var version int64
	if err := conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM chat_key_packages WHERE device_id = 'cdev_bob'),
		(SELECT version FROM chat_device_lists WHERE user_id = 'user-bob')`).Scan(&packages, &version); err != nil || packages != 0 || version != 1 {
		t.Fatalf("bob's packages %d, list version %d, %v; want none and 1", packages, version, err)
	}
	_, err = conn.Exec(ctx, `INSERT INTO chat_devices (id, user_id, workspace_id, ciphersuite, signature_key, credential, approved_with)
		VALUES ('cdev_dee', 'user-dee', 'ws-b5072', 1, '\x04', '\x0001037a6564', 'passkey')`)
	if pe := (*pgconn.PgError)(nil); !errors.As(err, &pe) || pe.Code != "23505" {
		t.Fatalf("a new device with the shared credential: %v; want a unique violation", err)
	}
}
