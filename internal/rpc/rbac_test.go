package rpc

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"github.com/discohaus/discopanel/internal/auth"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/rbac"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/logger"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
	"github.com/discohaus/discopanel/pkg/protometa"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	rServers  = optionsv1.ResourceType_RESOURCE_TYPE_SERVERS
	rUsers    = optionsv1.ResourceType_RESOURCE_TYPE_USERS
	rSettings = optionsv1.ResourceType_RESOURCE_TYPE_SETTINGS
	rTasks    = optionsv1.ResourceType_RESOURCE_TYPE_TASKS
	aRead     = optionsv1.ActionType_ACTION_TYPE_READ
	aCreate   = optionsv1.ActionType_ACTION_TYPE_CREATE
	aDelete   = optionsv1.ActionType_ACTION_TYPE_DELETE
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testRig(t *testing.T) *Server {
	t.Helper()
	cfg := &config.Config{}
	cfg.Database.Path = filepath.Join(t.TempDir(), "rbac.db")
	cfg.Database.AutoMigrate = true
	cfg.Auth.SessionTimeout = 3600
	cfg.Auth.Local.Enabled = true
	store, err := storage.NewSQLiteStore(cfg)
	must(t, err)
	t.Cleanup(func() { store.Close() })
	must(t, store.SeedSystemRoles())
	enforcer, err := rbac.NewEnforcer(store.DB())
	must(t, err)
	must(t, enforcer.SeedDefaultPolicies(false))
	authManager, err := auth.NewManager(store, enforcer, &cfg.Auth)
	must(t, err)
	return &Server{store: store, config: cfg, authManager: authManager, enforcer: enforcer, log: logger.New()}
}

func seedUser(t *testing.T, s *Server, name string, roles ...string) string {
	t.Helper()
	ctx := context.Background()
	user := &v1.User{Id: name, Username: name, AuthProvider: v1.AuthProvider_AUTH_PROVIDER_LOCAL, IsActive: true, PasswordHash: "x"}
	must(t, s.store.CreateUser(ctx, user))
	for _, role := range roles {
		must(t, s.store.AssignRole(ctx, user.Id, role, v1.RoleSource_ROLE_SOURCE_LOCAL))
	}
	token, _, err := s.authManager.GenerateApiToken(ctx, user.Id, name, nil)
	must(t, err)
	return token
}

func permKey(p *v1.Permission) string {
	res, act := "*", "*"
	if p.Resource != optionsv1.ResourceType_RESOURCE_TYPE_UNSPECIFIED {
		res = protometa.Name(p.Resource)
	}
	if p.Action != optionsv1.ActionType_ACTION_TYPE_UNSPECIFIED {
		act = protometa.Name(p.Action)
	}
	return res + ":" + act
}

// Ensures every RPC declares valid RBAC annotations
func TestEveryProcedureCarriesAnnotation(t *testing.T) {
	procedures := 0
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if fd.Package() != "discopanel.v1" {
			return true
		}
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				md := sd.Methods().Get(j)
				proc := fmt.Sprintf("/%s/%s", sd.FullName(), md.Name())
				procedures++
				perm := protometa.Perm(proc)
				if perm == nil {
					t.Errorf("%s has no rbac annotation", proc)
					continue
				}
				if perm.GetPublic() && perm.GetSession() {
					t.Errorf("%s marked both public and session", proc)
				}
				if !perm.GetPublic() && !perm.GetSession() &&
					(perm.Resource == optionsv1.ResourceType_RESOURCE_TYPE_UNSPECIFIED || perm.Action == optionsv1.ActionType_ACTION_TYPE_UNSPECIFIED) {
					t.Errorf("%s missing resource or action", proc)
				}
				if perm.ObjectIdField != "" {
					if f := md.Input().Fields().ByName(protoreflect.Name(perm.ObjectIdField)); f == nil || f.Kind() != protoreflect.StringKind {
						t.Errorf("%s object id field %q is not a request string", proc, perm.ObjectIdField)
					}
				}
				if perm.Scope != optionsv1.ObjectScope_OBJECT_SCOPE_UNSPECIFIED && perm.ObjectIdField == "" {
					t.Errorf("%s declares scope without object id field", proc)
				}
				if perm.GetCollection() && (perm.ObjectIdField != "" || perm.GetPublic() || perm.GetSession()) {
					t.Errorf("%s invalid collection annotation", proc)
				}
			}
		}
		return true
	})
	if procedures == 0 {
		t.Fatal("registry walk found no procedures")
	}
}

// Prevents silent permission drift in seeded system roles
func TestSeededDefaultRoleMatrix(t *testing.T) {
	s := testRig(t)
	browse := []string{
		"servers:read", "server_properties:read", "mods:read", "modpacks:read", "modules:read",
		"module_templates:read", "files:read", "tasks:read", "proxy:read",
	}
	ops := []string{"servers:start", "servers:stop", "servers:restart"}
	want := map[string][]string{
		"admin":     {"*:*"},
		"user":      append(append(slices.Clone(browse), ops...), "servers:command"),
		"module":    {"servers:read", "server_properties:read", "modpacks:read"},
		"doctor":    append([]string{"servers:read", "server_properties:read", "settings:read", "modpacks:read", "mods:read", "mods:create", "mods:update", "mods:delete"}, ops...),
		"bot":       append([]string{"servers:read", "servers:command", "modules:read", "modules:update", "files:read"}, ops...),
		"anonymous": browse,
	}

	matrix := s.enforcer.GetPermissionMatrix()
	if len(matrix) != len(want) {
		t.Fatalf("seeded %d roles, want %d", len(matrix), len(want))
	}
	for role, perms := range matrix {
		got := make([]string, 0, len(perms))
		for _, p := range perms {
			if p.ObjectId != "*" {
				t.Errorf("role %s seeded with object %q", role, p.ObjectId)
			}
			got = append(got, permKey(p))
		}
		expect := slices.Clone(want[role])
		slices.Sort(got)
		slices.Sort(expect)
		if !slices.Equal(got, expect) {
			t.Errorf("role %s grants %v want %v", role, got, expect)
		}
	}
	for _, tc := range []struct {
		roles []string
		res   optionsv1.ResourceType
		act   optionsv1.ActionType
		want  bool
	}{
		{[]string{"admin"}, rUsers, aDelete, true},
		{[]string{"user"}, rServers, aCreate, false},
		{[]string{"user", "doctor"}, rSettings, aRead, true},
		{[]string{"ghost"}, rServers, aRead, false},
		{nil, rServers, aRead, false},
	} {
		if ok, err := s.enforcer.Enforce(tc.roles, tc.res, tc.act, "*"); err != nil || ok != tc.want {
			t.Errorf("enforce(%v) = %v, %v; want %v", tc.roles, ok, err, tc.want)
		}
	}
}

// Ensures policy reseeding preserves operator edits and protects admin
func TestReseedKeepsRoleEdits(t *testing.T) {
	s := testRig(t)
	custom := []*v1.Permission{{Resource: rServers, Action: aRead}}
	must(t, s.enforcer.SetPermissionsForRole("user", custom))
	must(t, s.enforcer.SeedDefaultPolicies(false))
	if perms := s.enforcer.GetPermissionsForRole("user"); len(perms) != 1 || permKey(perms[0]) != "servers:read" {
		t.Fatalf("reseed overwrote edited role, got %d grants", len(perms))
	}
	if err := s.enforcer.SetPermissionsForRole("admin", custom); err == nil {
		t.Fatal("admin role edit must be rejected")
	}
}

func mount[Req, Resp any](mux *http.ServeMux, s *Server, proc string) {
	mux.Handle(proc, connect.NewUnaryHandler(proc, func(context.Context, *connect.Request[Req]) (*connect.Response[Resp], error) {
		return connect.NewResponse(new(Resp)), nil
	}, connect.WithInterceptors(s.authInterceptor())))
}

func call[Req, Resp any](base, proc, token string, msg *Req) error {
	req := connect.NewRequest(msg)
	if token != "" {
		req.Header().Set("Authorization", "Bearer "+token)
	}
	_, err := connect.NewClient[Req, Resp](http.DefaultClient, base+proc).CallUnary(context.Background(), req)
	return err
}

// Verifies auth interceptor enforces tokens, roles, and object scopes
func TestAuthInterceptor(t *testing.T) {
	s := testRig(t)
	ctx := context.Background()
	adminTok, userTok := seedUser(t, s, "boss", "admin"), seedUser(t, s, "player", "user")
	scopedTok, blindTok := seedUser(t, s, "tenant", "scoped"), seedUser(t, s, "auditor", "blind")

	must(t, s.store.CreateRole(ctx, &v1.Role{Id: "role-scoped", Name: "scoped"}))
	must(t, s.enforcer.SetPermissionsForRole("scoped", []*v1.Permission{{Resource: rServers, Action: aRead, ObjectId: "srv-1"}, {Resource: rTasks, Action: aRead, ObjectId: "srv-1"}}))
	must(t, s.store.CreateRole(ctx, &v1.Role{Id: "role-blind", Name: "blind"}))
	must(t, s.enforcer.SetPermissionsForRole("blind", []*v1.Permission{{Resource: rTasks, Action: aRead, ObjectId: "srv-1"}}))
	must(t, s.store.CreateScheduledTask(ctx, &v1.ScheduledTask{Id: "task-1", ServerId: "srv-1", Name: "backup"}))

	const ghost = "/discopanel.v1.GhostService/Poke"
	mux := http.NewServeMux()
	mount[v1.GetAuthStatusRequest, v1.GetAuthStatusResponse](mux, s, discopanelv1connect.AuthServiceGetAuthStatusProcedure)
	mount[v1.ListAPITokensRequest, v1.ListAPITokensResponse](mux, s, discopanelv1connect.AuthServiceListAPITokensProcedure)
	mount[v1.GetServerRequest, v1.GetServerResponse](mux, s, ghost)
	mount[v1.CreateServerRequest, v1.CreateServerResponse](mux, s, discopanelv1connect.ServerServiceCreateServerProcedure)
	mount[v1.GetServerRequest, v1.GetServerResponse](mux, s, discopanelv1connect.ServerServiceGetServerProcedure)
	mount[v1.IsCommandCompletionAvailableRequest, v1.IsCommandCompletionAvailableResponse](mux, s, discopanelv1connect.ServerServiceIsCommandCompletionAvailableProcedure)
	mount[v1.ListServersRequest, v1.ListServersResponse](mux, s, discopanelv1connect.ServerServiceListServersProcedure)
	mount[v1.GetTaskRequest, v1.GetTaskResponse](mux, s, discopanelv1connect.TaskServiceGetTaskProcedure)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	for _, tc := range []struct {
		name string
		want connect.Code
		err  error
	}{
		{"public", 0, call[v1.GetAuthStatusRequest, v1.GetAuthStatusResponse](ts.URL, discopanelv1connect.AuthServiceGetAuthStatusProcedure, "", &v1.GetAuthStatusRequest{})},
		{"session valid", 0, call[v1.ListAPITokensRequest, v1.ListAPITokensResponse](ts.URL, discopanelv1connect.AuthServiceListAPITokensProcedure, userTok, &v1.ListAPITokensRequest{})},
		{"session missing", connect.CodeUnauthenticated, call[v1.ListAPITokensRequest, v1.ListAPITokensResponse](ts.URL, discopanelv1connect.AuthServiceListAPITokensProcedure, "", &v1.ListAPITokensRequest{})},
		{"session bogus", connect.CodeUnauthenticated, call[v1.ListAPITokensRequest, v1.ListAPITokensResponse](ts.URL, discopanelv1connect.AuthServiceListAPITokensProcedure, "dp_bogus", &v1.ListAPITokensRequest{})},
		{"unannotated denies admin", connect.CodePermissionDenied, call[v1.GetServerRequest, v1.GetServerResponse](ts.URL, ghost, adminTok, &v1.GetServerRequest{})},
		{"user denied create", connect.CodePermissionDenied, call[v1.CreateServerRequest, v1.CreateServerResponse](ts.URL, discopanelv1connect.ServerServiceCreateServerProcedure, userTok, &v1.CreateServerRequest{})},
		{"admin creates", 0, call[v1.CreateServerRequest, v1.CreateServerResponse](ts.URL, discopanelv1connect.ServerServiceCreateServerProcedure, adminTok, &v1.CreateServerRequest{})},
		{"scoped match", 0, call[v1.GetServerRequest, v1.GetServerResponse](ts.URL, discopanelv1connect.ServerServiceGetServerProcedure, scopedTok, &v1.GetServerRequest{Id: "srv-1"})},
		{"completion availability requires command", connect.CodePermissionDenied, call[v1.IsCommandCompletionAvailableRequest, v1.IsCommandCompletionAvailableResponse](ts.URL, discopanelv1connect.ServerServiceIsCommandCompletionAvailableProcedure, scopedTok, &v1.IsCommandCompletionAvailableRequest{Id: "srv-1"})},
		{"completion availability allows command", 0, call[v1.IsCommandCompletionAvailableRequest, v1.IsCommandCompletionAvailableResponse](ts.URL, discopanelv1connect.ServerServiceIsCommandCompletionAvailableProcedure, userTok, &v1.IsCommandCompletionAvailableRequest{Id: "srv-1"})},
		{"scoped mismatch", connect.CodePermissionDenied, call[v1.GetServerRequest, v1.GetServerResponse](ts.URL, discopanelv1connect.ServerServiceGetServerProcedure, scopedTok, &v1.GetServerRequest{Id: "srv-2"})},
		{"scoped collection", 0, call[v1.ListServersRequest, v1.ListServersResponse](ts.URL, discopanelv1connect.ServerServiceListServersProcedure, scopedTok, &v1.ListServersRequest{})},
		{"grantless collection", connect.CodePermissionDenied, call[v1.ListServersRequest, v1.ListServersResponse](ts.URL, discopanelv1connect.ServerServiceListServersProcedure, blindTok, &v1.ListServersRequest{})},
		{"task scope match", 0, call[v1.GetTaskRequest, v1.GetTaskResponse](ts.URL, discopanelv1connect.TaskServiceGetTaskProcedure, scopedTok, &v1.GetTaskRequest{Id: "task-1"})},
		{"task scope missing", connect.CodeNotFound, call[v1.GetTaskRequest, v1.GetTaskResponse](ts.URL, discopanelv1connect.TaskServiceGetTaskProcedure, scopedTok, &v1.GetTaskRequest{Id: "nope"})},
	} {
		if tc.want == 0 && tc.err != nil {
			t.Errorf("%s failed %v", tc.name, tc.err)
		} else if tc.want != 0 && (tc.err == nil || connect.CodeOf(tc.err) != tc.want) {
			t.Errorf("%s got %v want %v", tc.name, tc.err, tc.want)
		}
	}
}
