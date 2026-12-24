package services

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect"
	"github.com/discohaus/discopanel/internal/auth"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
)

var _ discopanelv1connect.UserServiceHandler = (*UserService)(nil)

type UserService struct {
	store       *storage.Store
	authManager *auth.Manager
	log         *logger.Logger
}

func NewUserService(store *storage.Store, authManager *auth.Manager, log *logger.Logger) *UserService {
	return &UserService{
		store:       store,
		authManager: authManager,
		log:         log,
	}
}

func (s *UserService) ListUsers(ctx context.Context, req *connect.Request[v1.ListUsersRequest]) (*connect.Response[v1.ListUsersResponse], error) {
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		s.log.Error("Failed to list users: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list users"))
	}

	protoUsers := make([]*v1.User, 0, len(users))
	for _, user := range users {
		user.Roles, _ = s.store.GetUserRoleNames(ctx, user.Id)
		protoUsers = append(protoUsers, user.Redact())
	}

	return connect.NewResponse(&v1.ListUsersResponse{
		Users: protoUsers,
	}), nil
}

func (s *UserService) GetUser(ctx context.Context, req *connect.Request[v1.GetUserRequest]) (*connect.Response[v1.GetUserResponse], error) {
	msg := req.Msg
	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("user ID is required"))
	}

	user, err := s.store.GetUser(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("user not found"))
	}

	user.Roles, _ = s.store.GetUserRoleNames(ctx, user.Id)

	return connect.NewResponse(&v1.GetUserResponse{
		User: user.Redact(),
	}), nil
}

func (s *UserService) CreateUser(ctx context.Context, req *connect.Request[v1.CreateUserRequest]) (*connect.Response[v1.CreateUserResponse], error) {
	msg := req.Msg

	if msg.Username == "" || msg.Password == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("username and password are required"))
	}

	user, err := s.authManager.CreateLocalUser(ctx, msg.Username, msg.Email, msg.Password)
	if err != nil {
		s.log.Error("Failed to create user: %v", err)
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("failed to create user"))
	}

	for _, roleName := range msg.Roles {
		if err := s.store.AssignRole(ctx, user.Id, roleName, v1.RoleSource_ROLE_SOURCE_LOCAL); err != nil {
			s.log.Error("Failed to assign role %s to user %s: %v", roleName, user.Id, err)
		}
	}

	if len(msg.Roles) == 0 {
		defaultRoles, _ := s.store.GetDefaultRoles(ctx)
		for _, role := range defaultRoles {
			_ = s.store.AssignRole(ctx, user.Id, role.Name, v1.RoleSource_ROLE_SOURCE_LOCAL)
		}
	}

	user.Roles, _ = s.store.GetUserRoleNames(ctx, user.Id)

	return connect.NewResponse(&v1.CreateUserResponse{
		User: user.Redact(),
	}), nil
}

// Counts active users holding the admin role
func (s *UserService) countActiveAdmins(ctx context.Context) (int64, error) {
	var count int64
	err := s.store.DB().WithContext(ctx).
		Model(&v1.UserRole{}).
		Joins("JOIN users ON users.id = user_roles.user_id").
		Where("user_roles.role_name = ? AND users.is_active = ?", "admin", true).
		Distinct("user_roles.user_id").
		Count(&count).Error
	return count, err
}

func (s *UserService) UpdateUser(ctx context.Context, req *connect.Request[v1.UpdateUserRequest]) (*connect.Response[v1.UpdateUserResponse], error) {
	msg := req.Msg

	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("user ID is required"))
	}

	user, err := s.store.GetUser(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("user not found"))
	}

	currentRoles, err := s.store.GetUserRoleNames(ctx, user.Id)
	if err != nil {
		s.log.Error("Failed to get user roles: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to read user roles"))
	}

	// Prevent removing admin access from the last active admin
	wasAdmin := slices.Contains(currentRoles, "admin")
	removingAdmin := len(msg.Roles) > 0 && wasAdmin && !slices.Contains(msg.Roles, "admin")
	deactivating := msg.IsActive != nil && !*msg.IsActive && user.IsActive
	if user.IsActive && wasAdmin && (removingAdmin || deactivating) {
		activeAdmins, aerr := s.countActiveAdmins(ctx)
		if aerr != nil {
			s.log.Error("Failed to count active admins: %v", aerr)
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to verify admin accounts"))
		}
		if activeAdmins <= 1 {
			if removingAdmin {
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot remove admin role from the last active admin"))
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot deactivate the last active admin"))
		}
	}

	if msg.Email != nil {
		user.Email = msg.Email
	}
	if msg.IsActive != nil {
		user.IsActive = *msg.IsActive
	}

	if err := s.store.UpdateUser(ctx, user); err != nil {
		s.log.Error("Failed to update user: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to update user"))
	}

	if len(msg.Roles) > 0 {
		currentSet := make(map[string]bool)
		for _, r := range currentRoles {
			currentSet[r] = true
		}
		desiredSet := make(map[string]bool)
		for _, r := range msg.Roles {
			desiredSet[r] = true
		}

		for _, r := range currentRoles {
			if !desiredSet[r] {
				_ = s.store.UnassignRole(ctx, user.Id, r)
			}
		}

		for _, r := range msg.Roles {
			if !currentSet[r] {
				_ = s.store.AssignRole(ctx, user.Id, r, v1.RoleSource_ROLE_SOURCE_LOCAL)
			}
		}
	}

	user.Roles, _ = s.store.GetUserRoleNames(ctx, user.Id)

	return connect.NewResponse(&v1.UpdateUserResponse{
		User: user.Redact(),
	}), nil
}

func (s *UserService) DeleteUser(ctx context.Context, req *connect.Request[v1.DeleteUserRequest]) (*connect.Response[v1.DeleteUserResponse], error) {
	msg := req.Msg

	if msg.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("user ID is required"))
	}

	// Prevent users from deleting their own account
	if actor := auth.GetUserFromContext(ctx); actor != nil && actor.Id == msg.Id {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("you cannot delete your own account"))
	}

	// Keep at least one active admin account
	target, err := s.store.GetUser(ctx, msg.Id)
	if err == nil && target.IsActive {
		roles, rerr := s.store.GetUserRoleNames(ctx, msg.Id)
		if rerr != nil {
			s.log.Error("Failed to get user roles: %v", rerr)
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to verify user roles"))
		}
		if slices.Contains(roles, "admin") {
			admins, aerr := s.countActiveAdmins(ctx)
			if aerr != nil {
				s.log.Error("Failed to count active admins: %v", aerr)
				return nil, connect.NewError(connect.CodeInternal, errors.New("failed to verify admin accounts"))
			}
			if admins <= 1 {
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot delete the last active admin account"))
			}
		}
	}

	if err := s.store.DeleteUser(ctx, msg.Id); err != nil {
		s.log.Error("Failed to delete user: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to delete user"))
	}

	return connect.NewResponse(&v1.DeleteUserResponse{
		Message: "user deleted",
	}), nil
}
