package rbac

import (
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	gormadapter "github.com/casbin/gorm-adapter/v3"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	resUnspecified = optionsv1.ResourceType_RESOURCE_TYPE_UNSPECIFIED
	resServers     = optionsv1.ResourceType_RESOURCE_TYPE_SERVERS
	resMods        = optionsv1.ResourceType_RESOURCE_TYPE_MODS
	resModules     = optionsv1.ResourceType_RESOURCE_TYPE_MODULES
	resFiles       = optionsv1.ResourceType_RESOURCE_TYPE_FILES
	resTasks       = optionsv1.ResourceType_RESOURCE_TYPE_TASKS
	resProxy       = optionsv1.ResourceType_RESOURCE_TYPE_PROXY
	resUsers       = optionsv1.ResourceType_RESOURCE_TYPE_USERS
	resSettings    = optionsv1.ResourceType_RESOURCE_TYPE_SETTINGS

	actUnspecified = optionsv1.ActionType_ACTION_TYPE_UNSPECIFIED
	actRead        = optionsv1.ActionType_ACTION_TYPE_READ
	actCreate      = optionsv1.ActionType_ACTION_TYPE_CREATE
	actUpdate      = optionsv1.ActionType_ACTION_TYPE_UPDATE
	actDelete      = optionsv1.ActionType_ACTION_TYPE_DELETE
	actStart       = optionsv1.ActionType_ACTION_TYPE_START
	actStop        = optionsv1.ActionType_ACTION_TYPE_STOP
	actRestart     = optionsv1.ActionType_ACTION_TYPE_RESTART
	actCommand     = optionsv1.ActionType_ACTION_TYPE_COMMAND
)

func newTestEnforcer(t *testing.T) (*Enforcer, *gorm.DB) {
	t.Helper()

	dsn := filepath.Join(t.TempDir(), "rbac_test.db") + "?_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	if err := db.AutoMigrate(&gormadapter.CasbinRule{}); err != nil {
		t.Fatalf("failed to migrate casbin_rule table: %v", err)
	}

	e, err := NewEnforcer(db)
	if err != nil {
		t.Fatalf("NewEnforcer failed: %v", err)
	}
	if err := e.SeedDefaultPolicies(false); err != nil {
		t.Fatalf("SeedDefaultPolicies failed: %v", err)
	}
	return e, db
}

func TestEnforceAndEnforceAny(t *testing.T) {
	e, _ := newTestEnforcer(t)

	if err := e.SetPermissionsForRole("scoped", []*v1.Permission{
		{Resource: resServers, Action: actRead, ObjectId: "srv-1"},
		{Resource: resTasks, Action: actRead, ObjectId: "srv-1"},
	}); err != nil {
		t.Fatalf("SetPermissionsForRole(scoped) failed: %v", err)
	}
	if err := e.SetPermissionsForRole("server-admin", []*v1.Permission{
		{Resource: resServers, Action: actUnspecified, ObjectId: "*"},
	}); err != nil {
		t.Fatalf("SetPermissionsForRole(server-admin) failed: %v", err)
	}
	if err := e.SetPermissionsForRole("reader-all", []*v1.Permission{
		{Resource: resUnspecified, Action: actRead, ObjectId: "*"},
	}); err != nil {
		t.Fatalf("SetPermissionsForRole(reader-all) failed: %v", err)
	}

	// Verify Casbin role inheritance via grouping policy
	if _, err := e.enforcer.AddGroupingPolicy("lead", "scoped"); err != nil {
		t.Fatalf("AddGroupingPolicy failed: %v", err)
	}

	enforceCases := []struct {
		name   string
		roles  []string
		res    optionsv1.ResourceType
		act    optionsv1.ActionType
		objID  string
		expect bool
	}{
		{"admin wildcard", []string{"admin"}, resUsers, actDelete, "user-1", true},
		{"user allowed read", []string{"user"}, resServers, actRead, "srv-1", true},
		{"user allowed command", []string{"user"}, resServers, actCommand, "srv-1", true},
		{"user denied create", []string{"user"}, resServers, actCreate, "*", false},
		{"scoped matches object", []string{"scoped"}, resServers, actRead, "srv-1", true},
		{"scoped denies other object", []string{"scoped"}, resServers, actRead, "srv-2", false},
		{"scoped denies wildcard object", []string{"scoped"}, resServers, actRead, "*", false},
		{"action wildcard allows delete", []string{"server-admin"}, resServers, actDelete, "srv-9", true},
		{"action wildcard denies other resource", []string{"server-admin"}, resUsers, actRead, "*", false},
		{"resource wildcard allows any read", []string{"reader-all"}, resSettings, actRead, "*", true},
		{"resource wildcard denies write", []string{"reader-all"}, resSettings, actUpdate, "*", false},
		{"multi-role grants if any matches", []string{"ghost", "scoped"}, resServers, actRead, "srv-1", true},
		{"inherited role matches object", []string{"lead"}, resServers, actRead, "srv-1", true},
		{"inherited role denies other object", []string{"lead"}, resServers, actRead, "srv-2", false},
		{"empty roles denied", nil, resServers, actRead, "*", false},
	}

	for _, tc := range enforceCases {
		t.Run("Enforce/"+tc.name, func(t *testing.T) {
			got, err := e.Enforce(tc.roles, tc.res, tc.act, tc.objID)
			if err != nil {
				t.Fatalf("Enforce returned error: %v", err)
			}
			if got != tc.expect {
				t.Fatalf("Enforce(%v, %v, %v, %q) = %v, want %v", tc.roles, tc.res, tc.act, tc.objID, got, tc.expect)
			}
		})
	}

	enforceAnyCases := []struct {
		name   string
		roles  []string
		res    optionsv1.ResourceType
		act    optionsv1.ActionType
		expect bool
	}{
		{"admin wildcard", []string{"admin"}, resUsers, actDelete, true},
		{"scoped collection read allowed", []string{"scoped"}, resServers, actRead, true},
		{"scoped wrong action denied", []string{"scoped"}, resServers, actDelete, false},
		{"scoped wrong resource denied", []string{"scoped"}, resUsers, actRead, false},
		{"action wildcard matches", []string{"server-admin"}, resServers, actCreate, true},
		{"resource wildcard matches", []string{"reader-all"}, resProxy, actRead, true},
		{"multi-role matches", []string{"unknown", "scoped"}, resTasks, actRead, true},
		{"empty roles denied", nil, resServers, actRead, false},
	}

	for _, tc := range enforceAnyCases {
		t.Run("EnforceAny/"+tc.name, func(t *testing.T) {
			got, err := e.EnforceAny(tc.roles, tc.res, tc.act)
			if err != nil {
				t.Fatalf("EnforceAny returned error: %v", err)
			}
			if got != tc.expect {
				t.Fatalf("EnforceAny(%v, %v, %v) = %v, want %v", tc.roles, tc.res, tc.act, got, tc.expect)
			}
		})
	}
}

func TestRoleCRUDAndPersistence(t *testing.T) {
	e, db := newTestEnforcer(t)

	// Reject admin modifications regardless of casing
	if err := e.SetPermissionsForRole("admin", nil); err == nil {
		t.Fatal("expected error modifying admin role")
	}
	if err := e.SetPermissionsForRole("ADMIN", nil); err == nil {
		t.Fatal("expected error modifying ADMIN role")
	}
	if err := e.RenameRole("admin", "superadmin"); err == nil {
		t.Fatal("expected error renaming admin role")
	}
	if err := e.RenameRole("custom", "Admin"); err == nil {
		t.Fatal("expected error renaming into Admin role")
	}

	// Set permissions with empty object ID defaulting to "*" and nil entries ignored
	if err := e.SetPermissionsForRole("custom", []*v1.Permission{
		nil,
		{Resource: resServers, Action: actRead},
		{Resource: resMods, Action: actUpdate, ObjectId: "srv-42"},
	}); err != nil {
		t.Fatalf("SetPermissionsForRole(custom) failed: %v", err)
	}

	perms := e.GetPermissionsForRole("custom")
	if len(perms) != 2 {
		t.Fatalf("GetPermissionsForRole(custom) len = %d, want 2", len(perms))
	}
	var keys []string
	for _, p := range perms {
		keys = append(keys, fmt.Sprintf("%s:%s:%s", resourceName(p.Resource), actionName(p.Action), p.ObjectId))
	}
	slices.Sort(keys)
	wantKeys := []string{"mods:update:srv-42", "servers:read:*"}
	if !slices.Equal(keys, wantKeys) {
		t.Fatalf("got perms %v, want %v", keys, wantKeys)
	}

	// Verify matrix includes custom role
	matrix := e.GetPermissionMatrix()
	if len(matrix["custom"]) != 2 {
		t.Fatalf("GetPermissionMatrix()[custom] len = %d, want 2", len(matrix["custom"]))
	}

	// Rename same name is a no-op
	if err := e.RenameRole("custom", "custom"); err != nil {
		t.Fatalf("RenameRole same name failed: %v", err)
	}
	if len(e.GetPermissionsForRole("custom")) != 2 {
		t.Fatalf("same-name RenameRole altered permissions")
	}

	// Rename to new role
	if err := e.RenameRole("custom", "renamed"); err != nil {
		t.Fatalf("RenameRole failed: %v", err)
	}
	if len(e.GetPermissionsForRole("custom")) != 0 {
		t.Fatalf("old role still has permissions after rename")
	}
	if len(e.GetPermissionsForRole("renamed")) != 2 {
		t.Fatalf("new role has %d permissions, want 2", len(e.GetPermissionsForRole("renamed")))
	}

	// Verify persistence across LoadPolicy and a fresh Enforcer instance
	if err := e.LoadPolicy(); err != nil {
		t.Fatalf("LoadPolicy failed: %v", err)
	}
	allowed, err := e.Enforce([]string{"renamed"}, resMods, actUpdate, "srv-42")
	if err != nil || !allowed {
		t.Fatalf("after LoadPolicy, Enforce(renamed) = %v, %v; want true, nil", allowed, err)
	}

	reloaded, err := NewEnforcer(db)
	if err != nil {
		t.Fatalf("NewEnforcer(db) failed: %v", err)
	}
	allowed, err = reloaded.Enforce([]string{"renamed"}, resMods, actUpdate, "srv-42")
	if err != nil || !allowed {
		t.Fatalf("fresh Enforcer Enforce(renamed) = %v, %v; want true, nil", allowed, err)
	}

	// Clearing permissions removes access
	if err := e.SetPermissionsForRole("renamed", nil); err != nil {
		t.Fatalf("clearing role permissions failed: %v", err)
	}
	if len(e.GetPermissionsForRole("renamed")) != 0 {
		t.Fatalf("expected 0 permissions after clear")
	}
	allowed, err = e.Enforce([]string{"renamed"}, resServers, actRead, "*")
	if err != nil || allowed {
		t.Fatalf("after clear, Enforce(renamed) = %v, %v; want false, nil", allowed, err)
	}
}

// Verifies readers never observe a transient zero-permission or partial window
// while SetPermissionsForRole replaces a role's policy set.
func TestAtomicSetPermissionsNoTransientDenial(t *testing.T) {
	e, _ := newTestEnforcer(t)

	setA := []*v1.Permission{
		{Resource: resServers, Action: actRead, ObjectId: "*"},
		{Resource: resMods, Action: actRead, ObjectId: "*"},
		{Resource: resFiles, Action: actRead, ObjectId: "*"},
		{Resource: resTasks, Action: actRead, ObjectId: "*"},
		{Resource: resProxy, Action: actRead, ObjectId: "*"},
	}
	setB := []*v1.Permission{
		{Resource: resServers, Action: actRead, ObjectId: "*"},
		{Resource: resServers, Action: actStart, ObjectId: "*"},
		{Resource: resServers, Action: actStop, ObjectId: "*"},
		{Resource: resServers, Action: actRestart, ObjectId: "*"},
		{Resource: resModules, Action: actRead, ObjectId: "*"},
	}

	if err := e.SetPermissionsForRole("operator", setA); err != nil {
		t.Fatalf("initial SetPermissionsForRole failed: %v", err)
	}

	var (
		done     atomic.Bool
		errCount atomic.Int64
		denials  atomic.Int64
		partials atomic.Int64
		wg       sync.WaitGroup
	)

	const readers = 20
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !done.Load() {
				ok, err := e.Enforce([]string{"operator"}, resServers, actRead, "srv-1")
				if err != nil {
					errCount.Add(1)
				} else if !ok {
					denials.Add(1)
				}

				okAny, err := e.EnforceAny([]string{"operator"}, resServers, actRead)
				if err != nil {
					errCount.Add(1)
				} else if !okAny {
					denials.Add(1)
				}

				perms := e.GetPermissionsForRole("operator")
				if len(perms) != 5 {
					partials.Add(1)
				}
			}
		}()
	}

	const writers = 4
	const iterations = 20
	var writerWG sync.WaitGroup
	for w := range writers {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for i := range iterations {
				target := setA
				if (i+id)%2 == 1 {
					target = setB
				}
				if err := e.SetPermissionsForRole("operator", target); err != nil {
					errCount.Add(1)
				}
			}
		}(w)
	}

	writerWG.Wait()
	done.Store(true)
	wg.Wait()

	if errCount.Load() > 0 {
		t.Fatalf("observed %d unexpected errors during atomic role updates", errCount.Load())
	}
	if denials.Load() > 0 {
		t.Fatalf("observed %d transient permission denials during role updates", denials.Load())
	}
	if partials.Load() > 0 {
		t.Fatalf("observed %d partial/empty permission snapshots during role updates", partials.Load())
	}
}

// Heavy concurrency stress test running 32+ reader goroutines against concurrent
// writers mutating role permissions, direct policies, role renames, and policy reloads.
func TestConcurrentStress(t *testing.T) {
	e, _ := newTestEnforcer(t)

	permSet1 := []*v1.Permission{
		{Resource: resServers, Action: actRead, ObjectId: "*"},
		{Resource: resServers, Action: actStart, ObjectId: "srv-1"},
		{Resource: resTasks, Action: actRead, ObjectId: "*"},
	}
	permSet2 := []*v1.Permission{
		{Resource: resServers, Action: actRead, ObjectId: "*"},
		{Resource: resMods, Action: actCreate, ObjectId: "srv-1"},
		{Resource: resFiles, Action: actRead, ObjectId: "*"},
	}

	if err := e.SetPermissionsForRole("worker", permSet1); err != nil {
		t.Fatalf("SetPermissionsForRole(worker) failed: %v", err)
	}
	if err := e.SetPermissionsForRole("rename-a", permSet1); err != nil {
		t.Fatalf("SetPermissionsForRole(rename-a) failed: %v", err)
	}

	var (
		done          atomic.Bool
		errCount      atomic.Int64
		adminDenials  atomic.Int64
		workerDenials atomic.Int64
		readerWG      sync.WaitGroup
		writerWG      sync.WaitGroup
	)

	// 36 concurrent reader goroutines calling Enforce, EnforceAny, GetPermissionsForRole, GetPermissionMatrix
	const numReaders = 36
	for r := range numReaders {
		readerWG.Add(1)
		go func(id int) {
			defer readerWG.Done()
			for !done.Load() {
				switch id % 4 {
				case 0:
					ok, err := e.Enforce([]string{"admin"}, resUsers, actDelete, "*")
					if err != nil {
						errCount.Add(1)
					} else if !ok {
						adminDenials.Add(1)
					}
					ok, err = e.Enforce([]string{"worker"}, resServers, actRead, "srv-1")
					if err != nil {
						errCount.Add(1)
					} else if !ok {
						workerDenials.Add(1)
					}
				case 1:
					ok, err := e.EnforceAny([]string{"worker"}, resServers, actRead)
					if err != nil {
						errCount.Add(1)
					} else if !ok {
						workerDenials.Add(1)
					}
					if _, err := e.EnforceAny([]string{"rename-a", "rename-b"}, resServers, actRead); err != nil {
						errCount.Add(1)
					}
				case 2:
					perms := e.GetPermissionsForRole("worker")
					if len(perms) == 0 {
						workerDenials.Add(1)
					}
					_ = e.GetPermissionsForRole("ephemeral-role")
				case 3:
					matrix := e.GetPermissionMatrix()
					if len(matrix["admin"]) == 0 {
						adminDenials.Add(1)
					}
				}
			}
		}(r)
	}

	// Writer goroutines: SetPermissionsForRole on "worker"
	for w := range 3 {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for i := range 15 {
				perms := permSet1
				if (i+id)%2 == 1 {
					perms = permSet2
				}
				if err := e.SetPermissionsForRole("worker", perms); err != nil {
					errCount.Add(1)
				}
			}
		}(w)
	}

	// Writer goroutine: add and remove policies on a dedicated role
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := range 20 {
			obj := fmt.Sprintf("srv-%d", i%5)
			if err := e.SetPermissionsForRole("ephemeral-role", []*v1.Permission{
				{Resource: resServers, Action: actRead, ObjectId: obj},
			}); err != nil {
				errCount.Add(1)
			}
			if err := e.SetPermissionsForRole("ephemeral-role", nil); err != nil {
				errCount.Add(1)
			}
		}
	}()

	// Writer goroutine: RenameRole back and forth
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := range 15 {
			from, to := "rename-a", "rename-b"
			if i%2 == 1 {
				from, to = "rename-b", "rename-a"
			}
			if err := e.RenameRole(from, to); err != nil {
				errCount.Add(1)
			}
		}
	}()

	// Writer goroutine: LoadPolicy reloads from DB
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for range 15 {
			if err := e.LoadPolicy(); err != nil {
				errCount.Add(1)
			}
		}
	}()

	writerWG.Wait()
	done.Store(true)
	readerWG.Wait()

	if errCount.Load() > 0 {
		t.Fatalf("observed %d errors under concurrent stress", errCount.Load())
	}
	if adminDenials.Load() > 0 {
		t.Fatalf("observed %d admin denials under concurrent stress", adminDenials.Load())
	}
	if workerDenials.Load() > 0 {
		t.Fatalf("observed %d worker denials under concurrent stress", workerDenials.Load())
	}
}
