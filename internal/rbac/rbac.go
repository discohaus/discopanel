package rbac

import (
	"fmt"
	"strings"
	"sync"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"
	gormadapter "github.com/casbin/gorm-adapter/v3"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"gorm.io/gorm"
)

// Converts resource enum to Casbin policy string
func resourceName(r optionsv1.ResourceType) string {
	if r == optionsv1.ResourceType_RESOURCE_TYPE_UNSPECIFIED {
		return "*"
	}
	return protometa.Name(r)
}

// Converts action enum to Casbin policy string
func actionName(a optionsv1.ActionType) string {
	if a == optionsv1.ActionType_ACTION_TYPE_UNSPECIFIED {
		return "*"
	}
	return protometa.Name(a)
}

// Parses a Casbin policy row into a Permission
func permission(p []string) *v1.Permission {
	perm := &v1.Permission{ObjectId: p[3]}
	if p[1] != "*" {
		perm.Resource, _ = protometa.FromName[optionsv1.ResourceType](p[1])
	}
	if p[2] != "*" {
		perm.Action, _ = protometa.FromName[optionsv1.ActionType](p[2])
	}
	return perm
}

// Wraps Casbin SyncedEnforcer for role-based access control.
// mu guards compound multi-step mutations (SetPermissionsForRole, RenameRole,
// SeedDefaultPolicies, LoadPolicy) so readers never observe partial or
// transient zero-permission states, and protects iteration over GetPolicy()'s
// returned slice from concurrent policy mutations.
type Enforcer struct {
	mu       sync.RWMutex
	enforcer *casbin.SyncedEnforcer
}

// Creates GORM-backed Casbin enforcer without running Casbin auto-migrate
func NewEnforcer(db *gorm.DB) (*Enforcer, error) {
	session := db.Session(&gorm.Session{})
	gormadapter.TurnOffAutoMigrate(session)
	adapter, err := gormadapter.NewAdapterByDB(session)
	if err != nil {
		return nil, fmt.Errorf("failed to create casbin adapter: %w", err)
	}

	// RBAC model matching role, resource, action, and object
	m, err := model.NewModelFromString(`
[request_definition]
r = sub, res, act, obj

[policy_definition]
p = sub, res, act, obj

[role_definition]
g = _, _

[policy_effect]
e = some(where (p.eft == allow))

[matchers]
m = g(r.sub, p.sub) && (p.res == "*" || r.res == p.res) && (p.act == "*" || r.act == p.act) && (p.obj == "*" || r.obj == p.obj)
`)
	if err != nil {
		return nil, fmt.Errorf("failed to create casbin model: %w", err)
	}

	e, err := casbin.NewSyncedEnforcer(m, adapter)
	if err != nil {
		return nil, fmt.Errorf("failed to create casbin enforcer: %w", err)
	}

	if err := e.LoadPolicy(); err != nil {
		return nil, fmt.Errorf("failed to load casbin policy: %w", err)
	}

	return &Enforcer{enforcer: e}, nil
}

// Reloads policies from the database
func (e *Enforcer) LoadPolicy() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.enforcer.LoadPolicy()
}

// Default permission pair seeded for a role
type grant struct {
	resource optionsv1.ResourceType
	action   optionsv1.ActionType
}

// Builds read-only grants for the given resources
func readGrants(resources ...optionsv1.ResourceType) []grant {
	grants := make([]grant, len(resources))
	for i, r := range resources {
		grants[i] = grant{resource: r, action: optionsv1.ActionType_ACTION_TYPE_READ}
	}
	return grants
}

// Seeds default permissions for built-in roles
func (e *Enforcer) SeedDefaultPolicies(anonymousEnabled bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	browse := []optionsv1.ResourceType{
		optionsv1.ResourceType_RESOURCE_TYPE_SERVERS,
		optionsv1.ResourceType_RESOURCE_TYPE_SERVER_PROPERTIES,
		optionsv1.ResourceType_RESOURCE_TYPE_MODS,
		optionsv1.ResourceType_RESOURCE_TYPE_MODPACKS,
		optionsv1.ResourceType_RESOURCE_TYPE_MODULES,
		optionsv1.ResourceType_RESOURCE_TYPE_MODULE_TEMPLATES,
		optionsv1.ResourceType_RESOURCE_TYPE_FILES,
		optionsv1.ResourceType_RESOURCE_TYPE_TASKS,
		optionsv1.ResourceType_RESOURCE_TYPE_PROXY,
	}
	serverOps := []grant{
		{optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_START},
		{optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_STOP},
		{optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_RESTART},
	}

	policies := map[string][]grant{
		"admin": {{}}, // Empty grant seeds wildcard access
		"user": append(append(readGrants(browse...), serverOps...),
			grant{optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_COMMAND},
		),
		"module": readGrants(
			optionsv1.ResourceType_RESOURCE_TYPE_SERVERS,
			optionsv1.ResourceType_RESOURCE_TYPE_SERVER_PROPERTIES,
			optionsv1.ResourceType_RESOURCE_TYPE_MODPACKS,
		),
		// Permissions for built-in Doctor module
		"doctor": append(append(readGrants(
			optionsv1.ResourceType_RESOURCE_TYPE_SERVERS,
			optionsv1.ResourceType_RESOURCE_TYPE_SERVER_PROPERTIES,
			optionsv1.ResourceType_RESOURCE_TYPE_SETTINGS,
			optionsv1.ResourceType_RESOURCE_TYPE_MODPACKS,
			optionsv1.ResourceType_RESOURCE_TYPE_MODS,
		), serverOps...),
			grant{optionsv1.ResourceType_RESOURCE_TYPE_MODS, optionsv1.ActionType_ACTION_TYPE_CREATE},
			grant{optionsv1.ResourceType_RESOURCE_TYPE_MODS, optionsv1.ActionType_ACTION_TYPE_UPDATE},
			grant{optionsv1.ResourceType_RESOURCE_TYPE_MODS, optionsv1.ActionType_ACTION_TYPE_DELETE},
		),
		// Permissions for built-in chat bot module
		"bot": append(append(readGrants(
			optionsv1.ResourceType_RESOURCE_TYPE_SERVERS,
			optionsv1.ResourceType_RESOURCE_TYPE_MODULES,
			optionsv1.ResourceType_RESOURCE_TYPE_FILES,
		), serverOps...),
			grant{optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_COMMAND},
			grant{optionsv1.ResourceType_RESOURCE_TYPE_MODULES, optionsv1.ActionType_ACTION_TYPE_UPDATE},
		),
		"anonymous": readGrants(browse...),
	}

	for role, grants := range policies {
		existing, err := e.enforcer.GetFilteredPolicy(0, role)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			continue
		}

		for _, g := range grants {
			if _, err := e.enforcer.AddPolicy(role, resourceName(g.resource), actionName(g.action), "*"); err != nil {
				return err
			}
		}
	}

	// Ensure built-in module roles receive newly added grants
	for _, role := range []string{"module", "doctor", "bot"} {
		for _, g := range policies[role] {
			if _, err := e.enforcer.AddPolicy(role, resourceName(g.resource), actionName(g.action), "*"); err != nil {
				return err
			}
		}
	}

	return e.enforcer.SavePolicy()
}

// Checks if any role permits action on target object
func (e *Enforcer) Enforce(roles []string, resource optionsv1.ResourceType, action optionsv1.ActionType, objectID string) (bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	for _, role := range roles {
		allowed, err := e.enforcer.Enforce(role, resourceName(resource), actionName(action), objectID)
		if err != nil {
			return false, err
		}
		if allowed {
			return true, nil
		}
	}
	return false, nil
}

// Checks if any role permits action on any object
func (e *Enforcer) EnforceAny(roles []string, resource optionsv1.ResourceType, action optionsv1.ActionType) (bool, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()

	res, act := resourceName(resource), actionName(action)
	for _, role := range roles {
		policies, err := e.enforcer.GetFilteredPolicy(0, role)
		if err != nil {
			return false, err
		}
		for _, p := range policies {
			if len(p) < 4 {
				continue
			}
			if (p[1] == "*" || p[1] == res) && (p[2] == "*" || p[2] == act) {
				return true, nil
			}
		}
	}
	return false, nil
}

// Returns all permissions assigned to a role
func (e *Enforcer) GetPermissionsForRole(role string) []*v1.Permission {
	e.mu.RLock()
	defer e.mu.RUnlock()

	policies, err := e.enforcer.GetFilteredPolicy(0, role)
	if err != nil {
		return nil
	}
	perms := make([]*v1.Permission, 0, len(policies))
	for _, p := range policies {
		if len(p) >= 4 {
			perms = append(perms, permission(p))
		}
	}
	return perms
}

// Replaces permissions for a non-admin role
func (e *Enforcer) SetPermissionsForRole(role string, perms []*v1.Permission) error {
	if strings.EqualFold(role, "admin") {
		return fmt.Errorf("cannot modify admin role permissions")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if _, err := e.enforcer.RemoveFilteredPolicy(0, role); err != nil {
		return err
	}

	for _, p := range perms {
		if p == nil {
			continue
		}
		objectID := p.ObjectId
		if objectID == "" {
			objectID = "*"
		}
		_, err := e.enforcer.AddPolicy(role, resourceName(p.Resource), actionName(p.Action), objectID)
		if err != nil {
			return err
		}
	}

	return e.enforcer.SavePolicy()
}

// Moves Casbin policies to a renamed role
func (e *Enforcer) RenameRole(oldName, newName string) error {
	if strings.EqualFold(oldName, "admin") || strings.EqualFold(newName, "admin") {
		return fmt.Errorf("cannot modify admin role permissions")
	}
	if oldName == newName {
		return nil
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	policies, err := e.enforcer.GetFilteredPolicy(0, oldName)
	if err != nil {
		return err
	}
	if _, err := e.enforcer.RemoveFilteredPolicy(0, oldName); err != nil {
		return err
	}
	for _, p := range policies {
		if len(p) < 4 {
			continue
		}
		if _, err := e.enforcer.AddPolicy(newName, p[1], p[2], p[3]); err != nil {
			return err
		}
	}
	return e.enforcer.SavePolicy()
}

// Returns all permissions grouped by role name
func (e *Enforcer) GetPermissionMatrix() map[string][]*v1.Permission {
	e.mu.RLock()
	defer e.mu.RUnlock()

	policies, err := e.enforcer.GetPolicy()
	if err != nil {
		return nil
	}
	matrix := make(map[string][]*v1.Permission)
	for _, p := range policies {
		if len(p) >= 4 {
			matrix[p[0]] = append(matrix[p[0]], permission(p))
		}
	}
	return matrix
}
