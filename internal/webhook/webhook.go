package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/template"
	"time"

	"github.com/discohaus/discopanel/internal/alias"
	"github.com/discohaus/discopanel/internal/netguard"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Validation and delivery bounds for webhook tasks
const (
	MaxRetries          = 5
	MinRetryDelayMs     = 100
	MaxRetryDelayMs     = 60000
	DefaultRetryDelayMs = 1000
	MinTimeoutMs        = 1000
	MaxTimeoutMs        = 30000
	DefaultTimeoutMs    = 5000

	maxRetryBackoff        = 60 * time.Second
	maxBackoffShift        = 6
	maxTemplateOutputBytes = 64 << 10
	maxTemplateBudgetBytes = 256 << 10
	maxPrintfWidth         = 1024
	maxPrintfVerbs         = 64
)

var (
	errTemplateTooLarge = errors.New("rendered template exceeds 64 KiB limit")
	errRedirectBlocked  = errors.New("webhook redirects are not allowed")
)

// Outcome of a webhook delivery
type Result struct {
	Success      bool
	ResponseCode int
	ResponseBody string
	ErrorMessage string
	DurationMs   int64
	Attempts     int
}

// Event data rendered into webhook payloads
type Payload struct {
	Msg  *v1.WebhookPayload
	vars map[string]any
}

// Returns event name or manual if unspecified
func eventName(t v1.TriggeredEventType) string {
	if t == v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_UNSPECIFIED {
		return "manual"
	}
	return protometa.Name(t)
}

// Returns display title for an event
func eventTitle(t v1.TriggeredEventType) string {
	if t == v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_UNSPECIFIED {
		return "Manual"
	}
	return protometa.Label(t)
}

// Renders, signs, and sends a webhook with retries
func Deliver(ctx context.Context, cfg *v1.WebhookTaskConfig, payload *Payload) Result {
	start := time.Now()
	retries := int(cfg.MaxRetries)
	if retries < 0 {
		retries = 0
	} else if retries > MaxRetries {
		retries = MaxRetries
	}
	maxAttempts := 1 + retries

	retryBaseMs := int(cfg.RetryDelayMs)
	if retryBaseMs <= 0 {
		retryBaseMs = DefaultRetryDelayMs
	} else if retryBaseMs < MinRetryDelayMs {
		retryBaseMs = MinRetryDelayMs
	} else if retryBaseMs > MaxRetryDelayMs {
		retryBaseMs = MaxRetryDelayMs
	}

	var last Result
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		last = deliverOnce(ctx, cfg, payload)
		last.Attempts = attempt
		if last.Success {
			break
		}
		if attempt == maxAttempts {
			break
		}
		// Double retry delay up to cap after failed attempts
		shift := min(attempt-1, maxBackoffShift)
		delay := time.Duration(retryBaseMs) * time.Millisecond * time.Duration(1<<shift)
		if delay > maxRetryBackoff {
			delay = maxRetryBackoff
		}
		select {
		case <-ctx.Done():
			last.ErrorMessage = ctx.Err().Error()
			last.DurationMs = time.Since(start).Milliseconds()
			return last
		case <-time.After(delay):
		}
	}
	last.DurationMs = time.Since(start).Milliseconds()
	return last
}

func deliverOnce(ctx context.Context, cfg *v1.WebhookTaskConfig, payload *Payload) Result {
	start := time.Now()
	result := Result{}

	body, err := renderBody(cfg, payload)
	if err != nil {
		result.ErrorMessage = err.Error()
		result.DurationMs = time.Since(start).Milliseconds()
		return result
	}

	timeoutMs := int(cfg.TimeoutMs)
	if timeoutMs <= 0 {
		timeoutMs = DefaultTimeoutMs
	} else if timeoutMs < MinTimeoutMs {
		timeoutMs = MinTimeoutMs
	} else if timeoutMs > MaxTimeoutMs {
		timeoutMs = MaxTimeoutMs
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := CheckURL(cfg.Url); err != nil {
		result.ErrorMessage = err.Error()
		result.DurationMs = time.Since(start).Milliseconds()
		return result
	}
	// Allow internal dials only when URL explicitly names them
	reqCtx = netguard.WithLoopback(reqCtx, TargetsLoopback(cfg.Url))
	reqCtx = netguard.WithPrivate(reqCtx, TargetsPrivate(cfg.Url))

	req, err := http.NewRequestWithContext(reqCtx, "POST", cfg.Url, bytes.NewReader(body))
	if err != nil {
		result.ErrorMessage = fmt.Sprintf("request error: %v", err)
		result.DurationMs = time.Since(start).Milliseconds()
		return result
	}

	req.Header.Set("User-Agent", "DiscoPanel-Webhook/1.0")
	for k, v := range cfg.Headers {
		req.Header.Set(k, v)
	}
	// Set protocol and signature headers after custom headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-DiscoPanel-Event", eventName(payload.Msg.Event))
	req.Header.Set("X-DiscoPanel-Delivery", uuid.New().String())
	if cfg.Secret != "" {
		req.Header.Set("X-DiscoPanel-Signature", "sha256="+sign(body, cfg.Secret))
	} else {
		req.Header.Del("X-DiscoPanel-Signature")
	}

	client := &http.Client{
		Timeout:   timeout,
		Transport: guardedTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errRedirectBlocked
		},
	}
	resp, err := client.Do(req)
	result.DurationMs = time.Since(start).Milliseconds()
	if err != nil {
		if resp != nil {
			result.ResponseCode = resp.StatusCode
			resp.Body.Close()
		}
		result.ErrorMessage = err.Error()
		return result
	}
	defer resp.Body.Close()

	result.ResponseCode = resp.StatusCode
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	result.ResponseBody = string(bodyBytes)
	result.Success = resp.StatusCode >= 200 && resp.StatusCode < 300
	if !result.Success {
		result.ErrorMessage = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, result.ResponseBody)
	}
	return result
}

func renderBody(cfg *v1.WebhookTaskConfig, payload *Payload) ([]byte, error) {
	if cfg.PayloadTemplate != "" {
		return renderTemplate(cfg.PayloadTemplate, payload)
	}
	return protojson.Marshal(payload.Msg)
}

func sign(body []byte, secret string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// Builds flat template variables from server and host aliases
func templateVars(event v1.TriggeredEventType, timestamp time.Time, server *v1.Server, data map[string]string) map[string]any {
	name := eventName(event)
	vars := map[string]any{
		"event":      name,
		"is_" + name: true,
		"timestamp":  timestamp.Format(time.RFC3339),
		"title":      eventTitle(event),
		"player":     "",
	}
	rctx := alias.NewContext()
	rctx.Server = server
	for k, v := range alias.GetResolvedAliases(rctx) {
		path := strings.TrimSuffix(strings.TrimPrefix(k, "{{"), "}}")
		if strings.HasPrefix(path, "server.config.") {
			continue
		}
		if strings.HasPrefix(path, "server.") || strings.HasPrefix(path, "host.") {
			vars[strings.ReplaceAll(path, ".", "_")] = v
		}
	}
	for k, v := range data {
		vars[k] = v
	}
	return vars
}

// Caps template output bytes written during execution
type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.max {
		return 0, errTemplateTooLarge
	}
	return l.buf.Write(p)
}

// Tracks cumulative string allocations inside one template render
type templateBudget struct {
	remaining int
}

func (b *templateBudget) checkArgs(args []any) (int, error) {
	total, largest := 0, 0
	for _, a := range args {
		n := 0
		switch v := a.(type) {
		case string:
			n = len(v)
		case []byte:
			n = len(v)
		}
		if n > largest {
			largest = n
		}
		total += n
		if total > maxTemplateOutputBytes || total > b.remaining {
			return 0, errTemplateTooLarge
		}
	}
	return largest, nil
}

func (b *templateBudget) charge(n int) error {
	if n > maxTemplateOutputBytes || n > b.remaining {
		return errTemplateTooLarge
	}
	b.remaining -= n
	return nil
}

// Rejects excessive width, precision, or dynamic specifiers in printf
func validatePrintfFormat(format string) (int, error) {
	if len(format) > maxTemplateOutputBytes {
		return 0, errTemplateTooLarge
	}
	totalWidth, verbs := 0, 0
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		i++
		if i >= len(format) {
			break
		}
		if format[i] == '%' {
			continue
		}
		verbs++
		if verbs > maxPrintfVerbs {
			return 0, fmt.Errorf("printf format verb count exceeds %d", maxPrintfVerbs)
		}
		for i < len(format) {
			c := format[i]
			if c == '*' {
				return 0, fmt.Errorf("printf dynamic width is not allowed")
			}
			if c == '[' {
				end := strings.IndexByte(format[i+1:], ']')
				if end < 0 {
					return 0, fmt.Errorf("unclosed printf argument index")
				}
				i += end + 2
				continue
			}
			if c >= '0' && c <= '9' {
				n := 0
				for i < len(format) && format[i] >= '0' && format[i] <= '9' {
					n = n*10 + int(format[i]-'0')
					if n > maxPrintfWidth {
						return 0, fmt.Errorf("printf width or precision exceeds %d", maxPrintfWidth)
					}
					i++
				}
				totalWidth += n
				if totalWidth > maxTemplateOutputBytes {
					return 0, errTemplateTooLarge
				}
				continue
			}
			if c == '+' || c == '-' || c == '#' || c == ' ' || c == '.' {
				i++
				continue
			}
			break
		}
	}
	return verbs, nil
}

// Escapes string content for safe embedding in JSON literals
func escapeJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) < 2 {
		return ""
	}
	return string(b[1 : len(b)-1])
}

// Builds guarded template functions preventing memory exhaustion
func templateFuncs(budget *templateBudget) template.FuncMap {
	return template.FuncMap{
		"printf": func(format string, args ...any) (string, error) {
			verbs, err := validatePrintfFormat(format)
			if err != nil {
				return "", err
			}
			largest, err := budget.checkArgs(args)
			if err != nil {
				return "", err
			}
			if verbs > 0 && largest > maxTemplateOutputBytes/verbs {
				return "", errTemplateTooLarge
			}
			out := fmt.Sprintf(format, args...)
			if err := budget.charge(len(out)); err != nil {
				return "", err
			}
			return out, nil
		},
		"print": func(args ...any) (string, error) {
			if _, err := budget.checkArgs(args); err != nil {
				return "", err
			}
			out := fmt.Sprint(args...)
			if err := budget.charge(len(out)); err != nil {
				return "", err
			}
			return out, nil
		},
		"println": func(args ...any) (string, error) {
			if _, err := budget.checkArgs(args); err != nil {
				return "", err
			}
			out := fmt.Sprintln(args...)
			if err := budget.charge(len(out)); err != nil {
				return "", err
			}
			return out, nil
		},
		"html": func(args ...any) (string, error) {
			if _, err := budget.checkArgs(args); err != nil {
				return "", err
			}
			out := template.HTMLEscaper(args...)
			if err := budget.charge(len(out)); err != nil {
				return "", err
			}
			return out, nil
		},
		"js": func(args ...any) (string, error) {
			if _, err := budget.checkArgs(args); err != nil {
				return "", err
			}
			out := template.JSEscaper(args...)
			if err := budget.charge(len(out)); err != nil {
				return "", err
			}
			return out, nil
		},
		"urlquery": func(args ...any) (string, error) {
			if _, err := budget.checkArgs(args); err != nil {
				return "", err
			}
			out := template.URLQueryEscaper(args...)
			if err := budget.charge(len(out)); err != nil {
				return "", err
			}
			return out, nil
		},
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			if err := budget.charge(len(b)); err != nil {
				return "", err
			}
			return string(b), nil
		},
	}
}

func renderTemplate(tmplStr string, p *Payload) ([]byte, error) {
	if len(tmplStr) > maxTemplateOutputBytes {
		return nil, errTemplateTooLarge
	}
	budget := &templateBudget{remaining: maxTemplateBudgetBytes}
	tmpl, err := template.New("payload").Funcs(templateFuncs(budget)).Parse(tmplStr)
	if err != nil {
		return nil, fmt.Errorf("invalid template: %w", err)
	}

	trimmed := strings.TrimSpace(tmplStr)
	escapeStrings := (strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "{{")) ||
		strings.HasPrefix(trimmed, "[")
	var vars map[string]any
	if p != nil && len(p.vars) > 0 {
		vars = make(map[string]any, len(p.vars))
		for k, v := range p.vars {
			if escapeStrings {
				if s, ok := v.(string); ok {
					vars[k] = escapeJSONString(s)
					continue
				}
			}
			vars[k] = v
		}
	}

	buf := &limitedBuffer{max: maxTemplateOutputBytes}
	if err := tmpl.Execute(buf, vars); err != nil {
		return nil, fmt.Errorf("template execution failed: %w", err)
	}
	out := buf.buf.Bytes()
	if !json.Valid(out) {
		return nil, fmt.Errorf("template produced invalid JSON")
	}
	return out, nil
}

// Checks that payload template renders valid JSON
func ValidateTemplate(tmplStr string) error {
	if strings.TrimSpace(tmplStr) == "" {
		return nil
	}
	sample := BuildPayload(v1.TriggeredEventType_TRIGGERED_EVENT_TYPE_SERVER_START, &v1.Server{
		Id: "test-id", Name: "Test Server", Status: v1.ServerStatus_SERVER_STATUS_RUNNING,
		McVersion: "1.21", ModLoader: v1.ModLoader_MOD_LOADER_VANILLA,
		MaxPlayers: 20, Port: 25565,
	}, nil)
	_, err := renderTemplate(tmplStr, sample)
	return err
}

// Builds a redacted webhook payload for an event
func BuildPayload(event v1.TriggeredEventType, server *v1.Server, data map[string]string) *Payload {
	redacted := server.Redact()
	now := time.Now().UTC()
	p := &Payload{
		Msg: &v1.WebhookPayload{
			Event:     event,
			Timestamp: timestamppb.New(now),
			Server:    redacted,
			Data:      data,
		},
	}
	p.vars = templateVars(event, now, redacted, data)
	return p
}
