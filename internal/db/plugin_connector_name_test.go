package db

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/Mininglamp-OSS/octo-marketplace/internal/model"
	pluginrepo "github.com/Mininglamp-OSS/octo-marketplace/internal/repository/plugin"
	pluginsvc "github.com/Mininglamp-OSS/octo-marketplace/internal/service/plugin"
	"github.com/go-sql-driver/mysql"
	migrate "github.com/rubenv/sql-migrate"
)

func TestConnectorNameLifecycle(t *testing.T) {
	database := reviewDB(t)
	repo := pluginrepo.New(database)
	ctx := context.Background()
	sc := pluginrepo.Scope{CallerUID: "owner", SpaceID: "space-a"}
	create := func(id, name, kind string) error {
		_, err := repo.Create(ctx, sc, uploadNameMutation(id, name, kind, sc.SpaceID))
		return err
	}
	if err := create("connector-one", "Alpha", "connector"); err != nil {
		t.Fatal(err)
	}
	if err := create("connector-two", "Beta", "connector"); err != nil {
		t.Fatal(err)
	}
	// Another plugin type has its own namespace.
	if err := create("expert-one", "Alpha", "expert"); err != nil {
		t.Fatal(err)
	}
	p, err := repo.Get(ctx, sc, "connector-two")
	if err != nil {
		t.Fatal(err)
	}
	p.Name = " ＡＬＰＨＡ "
	if _, err := repo.Update(ctx, sc, pluginrepo.Mutation{Plugin: *p, OperatorID: "owner"}); !errors.Is(err, pluginrepo.ErrNameTaken) {
		t.Fatalf("rename collision: %v", err)
	}
	p.Name = " beta "
	if _, err := repo.Update(ctx, sc, pluginrepo.Mutation{Plugin: *p, OperatorID: "owner"}); err != nil {
		t.Fatalf("self rename: %v", err)
	}
	if _, err := database.Exec(`UPDATE plugins SET listing_state='delisted' WHERE plugin_id='connector-one'`); err != nil {
		t.Fatal(err)
	}
	if err := create("connector-three", "alpha", "connector"); !errors.Is(err, pluginrepo.ErrNameTaken) {
		t.Fatalf("delisted name was freed: %v", err)
	}
	// Even direct SQL writes are covered by the unique index/reservation trigger.
	if _, err := database.Exec(`UPDATE plugins SET plugin_name='Alpha',name_key='alpha' WHERE plugin_id='connector-two'`); err == nil {
		t.Fatal("database accepted a duplicate connector name")
	}
}

func TestConnectorNameMigrationPreservesLegacyRows(t *testing.T) {
	cfg, err := mysql.ParseDSN(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MultiStatements = false
	t.Setenv("TEST_MYSQL_DSN", cfg.FormatDSN())
	database := isolatedTestDB(t)
	before := migrationSourceThrough(t, "20261027-02-plugin-visibility-reviews.sql")
	if _, err := migrate.Exec(database, "mysql", before, migrate.Up); err != nil {
		t.Fatal(err)
	}
	// Historical duplicates have no keys. Do not silently rename them or prevent
	// startup; runtime writes must still detect their original names.
	seed(t, database, seedPlugin{id: "legacy-connector-a", typ: "connector", visibility: "private", manifest: `{"plugin_name":"Legacy"}`})
	seed(t, database, seedPlugin{id: "legacy-connector-b", typ: "connector", visibility: "private", manifest: `{"plugin_name":"Legacy"}`})
	if _, err := database.Exec(`UPDATE plugins SET plugin_name='Legacy' WHERE plugin_type='connector'`); err != nil {
		t.Fatal(err)
	}
	// This startup path runs with multiStatements disabled in the test DSN.
	if _, err := RunMigrations(database); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := database.QueryRow(`SELECT COUNT(*) FROM plugins WHERE plugin_type='connector' AND plugin_name='Legacy' AND name_key IS NULL`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("legacy rows changed: %d %v", count, err)
	}
	repo := pluginrepo.New(database)
	_, err = repo.Create(context.Background(), pluginrepo.Scope{CallerUID: "owner", SpaceID: "space-a"}, uploadNameMutation("legacy-collision", " legacy ", "connector", "space-a"))
	if !errors.Is(err, pluginrepo.ErrNameTaken) {
		t.Fatalf("legacy duplicate bypass: %v", err)
	}
}

// An admin edit of a Space-scoped connector must keep the row's stored Space.
// The UPDATE never writes space_id, so the scope it derives name_scope from is
// the persisted one. Nil-ing the Space on edit (the connector branch in
// adminEffectiveWrite) would move the row's name reservation into the global
// scope: a connector created before a same-named system connector existed then
// becomes unsaveable with 409 "display name already exists", and the row keeps
// space_id='space-a' while claiming the global name scope (issue #175).
func TestAdminConnectorEditKeepsSpaceScope(t *testing.T) {
	database := reviewDB(t)
	repo := pluginrepo.New(database)
	svc := pluginsvc.New(repo)
	ctx := context.Background()

	write := func(name string, visibility model.PluginVisibility) pluginsvc.WriteRequest {
		return pluginsvc.WriteRequest{
			Name: name, Type: model.PluginTypeConnector, Visibility: visibility,
			Manifest: json.RawMessage(`{"$schema":"cowork-plugin-manifest-2.0.json","plugin_name":"` + name + `","plugin_type":"connector","name":"shared-connector","description":"Scope fixture.","labels":[],"examples":[],"config":{}}`),
			Package:  json.RawMessage(`{"$schema":"cowork-plugin-package-2.0.json","connector":{"type":"mcp","source":"connector.shared"},"attachments":[{"path":"mcp.json","content_type":"raw","mime_type":"application/json","raw_content":"{\"mcpServers\":{}}"}]}`),
		}
	}
	owner := pluginsvc.Caller{UID: "owner", Name: "Owner", SpaceID: "space-a"}
	space, err := svc.Create(ctx, owner, write("Shared", model.PluginVisibilitySpace))
	if err != nil {
		t.Fatalf("create Space connector: %v", err)
	}
	// The Space connector predates the system catalog entry of the same name;
	// both are legal because a Space draft does not reserve the global namespace.
	admin := pluginsvc.Caller{UID: "market-admin", Name: "Admin", IsSystemAdmin: true}
	if _, err := svc.AdminCreate(ctx, admin, write("Shared", model.PluginVisibilitySystem)); err != nil {
		t.Fatalf("create system connector: %v", err)
	}

	// Metadata-only admin save: same display name, no rename.
	if _, err := svc.AdminUpdate(ctx, admin, space.Plugin.ID, write("Shared", model.PluginVisibilitySpace)); err != nil {
		t.Fatalf("admin edit of a Space connector: %v", err)
	}
	var spaceID, nameScope string
	if err := database.QueryRow(`SELECT COALESCE(space_id,''),name_scope FROM plugins WHERE plugin_id=?`, space.Plugin.ID).Scan(&spaceID, &nameScope); err != nil {
		t.Fatal(err)
	}
	if spaceID != "space-a" || nameScope != "space-a" {
		t.Fatalf("edited connector scope = space_id %q name_scope %q, want both %q", spaceID, nameScope, "space-a")
	}
}
