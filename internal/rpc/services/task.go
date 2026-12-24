package services

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/discohaus/discopanel/internal/auth"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/internal/scheduler"
	"github.com/discohaus/discopanel/internal/webhook"
	"github.com/discohaus/discopanel/pkg/logger"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Mask returned in place of stored webhook credentials
const maskedWebhookValue = "********"

var _ discopanelv1connect.TaskServiceHandler = (*TaskService)(nil)

// Manages scheduled server tasks and execution history
type TaskService struct {
	store       *storage.Store
	scheduler   *scheduler.Scheduler
	authManager *auth.Manager
	rec         *metrics.Recorder
	log         *logger.Logger
}

// Creates a new task service
func NewTaskService(store *storage.Store, sched *scheduler.Scheduler, authManager *auth.Manager, rec *metrics.Recorder, log *logger.Logger) *TaskService {
	return &TaskService{
		store:       store,
		scheduler:   sched,
		authManager: authManager,
		rec:         rec,
		log:         log,
	}
}

// Lists scheduled tasks for a server or all servers
func (s *TaskService) ListTasks(ctx context.Context, req *connect.Request[v1.ListTasksRequest]) (*connect.Response[v1.ListTasksResponse], error) {
	var tasks []*v1.ScheduledTask
	var err error
	if req.Msg.ServerId != "" {
		tasks, err = s.store.ListServerScheduledTasks(ctx, req.Msg.ServerId)
	} else {
		tasks, err = s.store.ListScheduledTasks(ctx)
	}
	if err != nil {
		s.log.Error("Failed to list tasks: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list tasks"))
	}

	protoTasks := make([]*v1.ScheduledTask, len(tasks))
	for i, task := range tasks {
		protoTasks[i] = sanitizeTaskResponse(task)
	}

	return connect.NewResponse(&v1.ListTasksResponse{
		Tasks: protoTasks,
	}), nil
}

// Returns a scheduled task by ID
func (s *TaskService) GetTask(ctx context.Context, req *connect.Request[v1.GetTaskRequest]) (*connect.Response[v1.GetTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}

	return connect.NewResponse(&v1.GetTaskResponse{
		Task: sanitizeTaskResponse(task),
	}), nil
}

// Creates a new scheduled task
func (s *TaskService) CreateTask(ctx context.Context, req *connect.Request[v1.CreateTaskRequest]) (*connect.Response[v1.CreateTaskResponse], error) {
	msg := req.Msg

	_, err := getServer(ctx, s.store, msg.ServerId)
	if err != nil {
		return nil, err
	}

	if msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name is required"))
	}

	scheduleType := msg.Schedule
	if scheduleType == v1.ScheduleType_SCHEDULE_TYPE_CRON && msg.CronExpr != "" {
		if err := s.scheduler.ValidateCronExpr(msg.CronExpr); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid cron expression: %v", err))
		}
	}

	taskType := msg.TaskType
	eventTriggers := msg.EventTriggers
	if scheduleType == v1.ScheduleType_SCHEDULE_TYPE_EVENT && len(eventTriggers) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("at least one event_trigger is required for event-scheduled tasks"))
	}

	if err := requireTaskTypePermission(ctx, s.authManager, taskType); err != nil {
		return nil, err
	}

	if taskType == v1.TaskType_TASK_TYPE_WEBHOOK {
		if err := validateWebhookConfig(msg.WebhookConfig); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if err := requireAdminChange(ctx, s.authManager, webhook.TargetsPrivateOrLoopback(msg.WebhookConfig.GetUrl()), "a webhook to a private or panel host"); err != nil {
			return nil, err
		}
	}

	task := &v1.ScheduledTask{
		Id:            uuid.New().String(),
		ServerId:      msg.ServerId,
		Name:          msg.Name,
		Description:   msg.Description,
		TaskType:      taskType,
		Status:        v1.TaskStatus_TASK_STATUS_ENABLED,
		Schedule:      scheduleType,
		CronExpr:      msg.CronExpr,
		IntervalSecs:  msg.IntervalSecs,
		Timezone:      msg.Timezone,
		CommandConfig: msg.CommandConfig,
		BackupConfig:  msg.BackupConfig,
		ScriptConfig:  msg.ScriptConfig,
		WebhookConfig: msg.WebhookConfig,
		Timeout:       msg.Timeout,
		RetryCount:    msg.RetryCount,
		RetryDelay:    msg.RetryDelay,
		RequireOnline: msg.RequireOnline,
		EventTriggers: eventTriggers,
	}

	if task.Timezone == "" {
		task.Timezone = "UTC"
	}
	if task.Timeout == 0 {
		task.Timeout = 300
	}

	if msg.RunAt != nil {
		task.RunAt = msg.RunAt
	}

	// Reject schedules that cannot compute a next run
	nextRun, err := s.scheduler.CalculateNextRun(task)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid schedule: %w", err))
	}
	task.NextRun = nextRunPb(nextRun)

	if err := s.store.CreateScheduledTask(ctx, task); err != nil {
		s.log.Error("Failed to create task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create task"))
	}

	s.log.Info("Created scheduled task: %s for server %s", task.Name, task.ServerId)
	s.rec.Record(ctx, task.ServerId, v1.ServerActionKind_SERVER_ACTION_KIND_TASK_CREATE, metrics.Attrs{"task": task.Name, "type": protometa.Name(task.TaskType)}, "created task %q", task.Name)

	return connect.NewResponse(&v1.CreateTaskResponse{
		Task: sanitizeTaskResponse(task),
	}), nil
}

// Updates an existing scheduled task
func (s *TaskService) UpdateTask(ctx context.Context, req *connect.Request[v1.UpdateTaskRequest]) (*connect.Response[v1.UpdateTaskResponse], error) {
	msg := req.Msg

	task, err := s.store.GetScheduledTask(ctx, msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}
	storedTaskType := task.TaskType
	var storedWebhook *v1.WebhookTaskConfig
	if storedTaskType == v1.TaskType_TASK_TYPE_WEBHOOK {
		storedWebhook = proto.CloneOf(task.WebhookConfig)
	}

	if msg.Name != nil {
		task.Name = *msg.Name
	}
	if msg.Description != nil {
		task.Description = *msg.Description
	}
	if msg.TaskType != nil {
		task.TaskType = *msg.TaskType
	}
	if msg.Schedule != nil {
		task.Schedule = *msg.Schedule
	}
	if msg.CronExpr != nil {
		if task.Schedule == v1.ScheduleType_SCHEDULE_TYPE_CRON && *msg.CronExpr != "" {
			if err := s.scheduler.ValidateCronExpr(*msg.CronExpr); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid cron expression: %v", err))
			}
		}
		task.CronExpr = *msg.CronExpr
	}
	if msg.IntervalSecs != nil {
		task.IntervalSecs = *msg.IntervalSecs
	}
	if msg.RunAt != nil {
		task.RunAt = msg.RunAt
	}
	if msg.Timezone != nil {
		task.Timezone = *msg.Timezone
	}
	if msg.CommandConfig != nil {
		task.CommandConfig = msg.CommandConfig
	}
	if msg.BackupConfig != nil {
		task.BackupConfig = msg.BackupConfig
	}
	if msg.ScriptConfig != nil {
		task.ScriptConfig = msg.ScriptConfig
	}
	if msg.WebhookConfig != nil {
		merged, err := mergeMaskedWebhookConfig(msg.WebhookConfig, storedWebhook)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		task.WebhookConfig = merged
	}
	if msg.Timeout != nil {
		task.Timeout = *msg.Timeout
	}
	if msg.RetryCount != nil {
		task.RetryCount = *msg.RetryCount
	}
	if msg.RetryDelay != nil {
		task.RetryDelay = *msg.RetryDelay
	}
	if msg.RequireOnline != nil {
		task.RequireOnline = *msg.RequireOnline
	}
	if msg.ClearEventTriggers {
		task.EventTriggers = nil
	}
	if len(msg.EventTriggers) > 0 {
		task.EventTriggers = msg.EventTriggers
	}

	if task.Schedule == v1.ScheduleType_SCHEDULE_TYPE_EVENT && len(task.EventTriggers) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("at least one event_trigger is required for event-scheduled tasks"))
	}

	if err := requireAdminChange(ctx, s.authManager, storedTaskType == v1.TaskType_TASK_TYPE_SCRIPT, "script tasks"); err != nil {
		return nil, err
	}
	if err := requireTaskTypePermission(ctx, s.authManager, task.TaskType); err != nil {
		return nil, err
	}

	if task.TaskType == v1.TaskType_TASK_TYPE_WEBHOOK {
		if err := validateWebhookConfig(task.WebhookConfig); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		// Require admin rights to edit private or loopback webhooks
		storedInternal := storedWebhook != nil && webhook.TargetsPrivateOrLoopback(storedWebhook.GetUrl())
		nextInternal := webhook.TargetsPrivateOrLoopback(task.WebhookConfig.GetUrl())
		webhookChanged := !proto.Equal(task.WebhookConfig, storedWebhook)
		if err := requireAdminChange(ctx, s.authManager, (storedInternal || nextInternal) && webhookChanged, "a webhook to a private or panel host"); err != nil {
			return nil, err
		}
	}

	// Reject schedules that cannot compute a next run
	nextRun, err := s.scheduler.CalculateNextRun(task)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid schedule: %w", err))
	}
	task.NextRun = nextRunPb(nextRun)

	if err := s.store.UpdateScheduledTask(ctx, task); err != nil {
		s.log.Error("Failed to update task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to update task"))
	}

	s.log.Info("Updated scheduled task: %s", task.Name)
	s.rec.Record(ctx, task.ServerId, v1.ServerActionKind_SERVER_ACTION_KIND_TASK_UPDATE, metrics.Attrs{"task": task.Name}, "updated task %q", task.Name)

	return connect.NewResponse(&v1.UpdateTaskResponse{
		Task: sanitizeTaskResponse(task),
	}), nil
}

// Deletes a scheduled task
func (s *TaskService) DeleteTask(ctx context.Context, req *connect.Request[v1.DeleteTaskRequest]) (*connect.Response[v1.DeleteTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}

	if err := s.store.DeleteScheduledTask(ctx, req.Msg.Id); err != nil {
		s.log.Error("Failed to delete task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete task"))
	}

	s.log.Info("Deleted scheduled task: %s", task.Name)
	s.rec.Record(ctx, task.ServerId, v1.ServerActionKind_SERVER_ACTION_KIND_TASK_DELETE, metrics.Attrs{"task": task.Name}, "deleted task %q", task.Name)

	return connect.NewResponse(&v1.DeleteTaskResponse{}), nil
}

// Enables or disables a scheduled task
func (s *TaskService) ToggleTask(ctx context.Context, req *connect.Request[v1.ToggleTaskRequest]) (*connect.Response[v1.ToggleTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}
	if err := requireTaskTypePermission(ctx, s.authManager, task.TaskType); err != nil {
		return nil, err
	}

	task.Status = req.Msg.Status

	// Recalculate next run if enabling
	if task.Status == v1.TaskStatus_TASK_STATUS_ENABLED {
		nextRun, err := s.scheduler.CalculateNextRun(task)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid schedule: %w", err))
		}
		task.NextRun = nextRunPb(nextRun)
	}

	if err := s.store.UpdateScheduledTask(ctx, task); err != nil {
		s.log.Error("Failed to toggle task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to toggle task"))
	}

	s.log.Info("Toggled task %s to status %s", task.Name, task.Status)
	s.rec.Record(ctx, task.ServerId, v1.ServerActionKind_SERVER_ACTION_KIND_TASK_TOGGLE, metrics.Attrs{"task": task.Name, "status": protometa.Name(task.Status)}, "set task %q to %s", task.Name, protometa.Name(task.Status))

	return connect.NewResponse(&v1.ToggleTaskResponse{
		Task: sanitizeTaskResponse(task),
	}), nil
}

// Manually triggers a scheduled task execution
func (s *TaskService) TriggerTask(ctx context.Context, req *connect.Request[v1.TriggerTaskRequest]) (*connect.Response[v1.TriggerTaskResponse], error) {
	task, err := s.store.GetScheduledTask(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("task not found"))
	}
	if err := requireTaskTypePermission(ctx, s.authManager, task.TaskType); err != nil {
		return nil, err
	}

	execution, err := s.scheduler.TriggerTask(ctx, req.Msg.Id)
	if err != nil {
		s.log.Error("Failed to trigger task: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to trigger task: %v", err))
	}

	execution.Task = nil
	execution.Server = nil
	return connect.NewResponse(&v1.TriggerTaskResponse{
		Execution: execution,
	}), nil
}

// Lists execution history for a task
func (s *TaskService) ListTaskExecutions(ctx context.Context, req *connect.Request[v1.ListTaskExecutionsRequest]) (*connect.Response[v1.ListTaskExecutionsResponse], error) {
	limit := int(req.Msg.Limit)
	if limit == 0 {
		limit = 50
	}

	executions, err := s.store.ListTaskExecutions(ctx, req.Msg.TaskId, limit)
	if err != nil {
		s.log.Error("Failed to list task executions: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list executions"))
	}

	protoExecs := make([]*v1.TaskExecution, len(executions))
	for i, exec := range executions {
		exec.Task = nil
		exec.Server = nil
		protoExecs[i] = exec
	}

	return connect.NewResponse(&v1.ListTaskExecutionsResponse{
		Executions: protoExecs,
	}), nil
}

// Lists execution history for a server
func (s *TaskService) ListServerExecutions(ctx context.Context, req *connect.Request[v1.ListServerExecutionsRequest]) (*connect.Response[v1.ListServerExecutionsResponse], error) {
	limit := int(req.Msg.Limit)
	if limit == 0 {
		limit = 50
	}

	executions, err := s.store.ListServerTaskExecutions(ctx, req.Msg.ServerId, limit)
	if err != nil {
		s.log.Error("Failed to list server executions: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list executions"))
	}

	protoExecs := make([]*v1.TaskExecution, len(executions))
	for i, exec := range executions {
		exec.Task = nil
		exec.Server = nil
		protoExecs[i] = exec
	}

	return connect.NewResponse(&v1.ListServerExecutionsResponse{
		Executions: protoExecs,
	}), nil
}

// Returns a specific task execution
func (s *TaskService) GetTaskExecution(ctx context.Context, req *connect.Request[v1.GetTaskExecutionRequest]) (*connect.Response[v1.GetTaskExecutionResponse], error) {
	execution, err := s.store.GetTaskExecution(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("execution not found"))
	}

	execution.Task = nil
	execution.Server = nil
	return connect.NewResponse(&v1.GetTaskExecutionResponse{
		Execution: execution,
	}), nil
}

// Cancels a running task execution
func (s *TaskService) CancelExecution(ctx context.Context, req *connect.Request[v1.CancelExecutionRequest]) (*connect.Response[v1.CancelExecutionResponse], error) {
	if err := s.scheduler.CancelExecution(req.Msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("execution not found or already finished"))
	}

	execution, err := s.store.GetTaskExecution(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("execution not found"))
	}

	execution.Task = nil
	execution.Server = nil
	return connect.NewResponse(&v1.CancelExecutionResponse{
		Execution: execution,
	}), nil
}

// Validates webhook URL, timing limits, and optional payload template
func validateWebhookConfig(wcfg *v1.WebhookTaskConfig) error {
	if wcfg.GetUrl() == "" {
		return fmt.Errorf("webhook URL is required")
	}
	if err := webhook.CheckURL(wcfg.GetUrl()); err != nil {
		return err
	}
	if wcfg.MaxRetries < 0 || wcfg.MaxRetries > webhook.MaxRetries {
		return fmt.Errorf("max_retries must be between 0 and %d", webhook.MaxRetries)
	}
	if wcfg.RetryDelayMs != 0 && (wcfg.RetryDelayMs < webhook.MinRetryDelayMs || wcfg.RetryDelayMs > webhook.MaxRetryDelayMs) {
		return fmt.Errorf("retry_delay_ms must be between %d and %d", webhook.MinRetryDelayMs, webhook.MaxRetryDelayMs)
	}
	if wcfg.TimeoutMs != 0 && (wcfg.TimeoutMs < webhook.MinTimeoutMs || wcfg.TimeoutMs > webhook.MaxTimeoutMs) {
		return fmt.Errorf("timeout_ms must be between %d and %d", webhook.MinTimeoutMs, webhook.MaxTimeoutMs)
	}
	if wcfg.PayloadTemplate != "" {
		if err := webhook.ValidateTemplate(wcfg.PayloadTemplate); err != nil {
			return fmt.Errorf("invalid payload template: %v", err)
		}
	}
	return nil
}

// Strips server relation and masks webhook secrets for responses
func sanitizeTaskResponse(task *v1.ScheduledTask) *v1.ScheduledTask {
	if task == nil {
		return nil
	}
	task.Server = nil
	if task.WebhookConfig != nil {
		task.WebhookConfig = maskWebhookConfig(task.WebhookConfig)
	}
	return task
}

// Returns cloned webhook config with secret and headers masked
func maskWebhookConfig(cfg *v1.WebhookTaskConfig) *v1.WebhookTaskConfig {
	if cfg == nil {
		return nil
	}
	cloned := proto.CloneOf(cfg)
	if cloned.Secret != "" {
		cloned.Secret = maskedWebhookValue
	}
	if len(cloned.Headers) > 0 {
		masked := make(map[string]string, len(cloned.Headers))
		for k, v := range cloned.Headers {
			if v != "" {
				masked[k] = maskedWebhookValue
			} else {
				masked[k] = ""
			}
		}
		cloned.Headers = masked
	}
	return cloned
}

// Preserves stored webhook secrets when URL stays unchanged
func mergeMaskedWebhookConfig(incoming, stored *v1.WebhookTaskConfig) (*v1.WebhookTaskConfig, error) {
	merged := proto.CloneOf(incoming)
	if merged == nil || stored == nil {
		return merged, nil
	}
	urlChanged := merged.GetUrl() != stored.GetUrl()
	if merged.Secret == maskedWebhookValue {
		if urlChanged {
			return nil, fmt.Errorf("re-enter webhook secret when changing the URL")
		}
		merged.Secret = stored.Secret
	}
	if len(merged.Headers) > 0 && len(stored.Headers) > 0 {
		for k, v := range merged.Headers {
			if v == maskedWebhookValue {
				if prev, ok := stored.Headers[k]; ok {
					if urlChanged {
						return nil, fmt.Errorf("re-enter masked header %q when changing the URL", k)
					}
					merged.Headers[k] = prev
				}
			}
		}
	}
	return merged, nil
}

// Checks caller permission for the task action
func requireTaskTypePermission(ctx context.Context, am *auth.Manager, taskType v1.TaskType) error {
	switch taskType {
	case v1.TaskType_TASK_TYPE_COMMAND:
		if !am.Can(ctx, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_COMMAND) {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("command tasks require servers:command permission"))
		}
	case v1.TaskType_TASK_TYPE_RESTART:
		if !am.Can(ctx, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_RESTART) {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("restart tasks require servers:restart permission"))
		}
	case v1.TaskType_TASK_TYPE_START:
		if !am.Can(ctx, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_START) {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("start tasks require servers:start permission"))
		}
	case v1.TaskType_TASK_TYPE_STOP:
		if !am.Can(ctx, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_STOP) {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("stop tasks require servers:stop permission"))
		}
	case v1.TaskType_TASK_TYPE_BACKUP:
		if !am.Can(ctx, optionsv1.ResourceType_RESOURCE_TYPE_SERVERS, optionsv1.ActionType_ACTION_TYPE_UPDATE) {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("backup tasks require servers:update permission"))
		}
	case v1.TaskType_TASK_TYPE_SCRIPT:
		return requireAdminChange(ctx, am, true, "script tasks")
	case v1.TaskType_TASK_TYPE_WEBHOOK:
		return nil
	default:
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported task type"))
	}
	return nil
}

// Returns current scheduler status
func (s *TaskService) GetSchedulerStatus(ctx context.Context, req *connect.Request[v1.GetSchedulerStatusRequest]) (*connect.Response[v1.GetSchedulerStatusResponse], error) {
	return connect.NewResponse(s.scheduler.GetStatus()), nil
}

// Converts optional next run time to proto timestamp
func nextRunPb(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}
