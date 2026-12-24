package logger

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Buffered logs and active stream state for one key
type LogStream struct {
	key         string
	logs        []*v1.LogEntry
	maxEntries  int
	containerID string
	active      bool
	gen         int // Incremented per stream to ignore stale goroutines
	cancelFunc  context.CancelFunc
	seedDone    chan struct{} // Closed once initial history finishes loading
	mu          sync.RWMutex
}

// Subset of the Docker client needed for log streaming
type logSource interface {
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerLogs(ctx context.Context, containerID string, options container.LogsOptions) (io.ReadCloser, error)
}

// Maximum console line length before truncation
const maxLogLineBytes = 1 << 20

// Initial bufio read buffer size for container log streams
const logReadBuffer = 64 << 10

// Manages buffered container logs and live subscribers per key
type LogStreamer struct {
	docker      logSource
	streams     map[string]*LogStream
	mu          sync.RWMutex
	log         *Logger
	maxEntries  int
	subscribers map[string]map[chan *v1.LogEntry]bool
	subMu       sync.RWMutex
}

func NewLogStreamer(dockerClient *client.Client, log *Logger, maxEntriesPerStream int) *LogStreamer {
	return newLogStreamer(dockerClient, log, maxEntriesPerStream)
}

// Creates a streamer backed by a custom logSource
func newLogStreamer(source logSource, log *Logger, maxEntriesPerStream int) *LogStreamer {
	if maxEntriesPerStream <= 0 {
		maxEntriesPerStream = 10000
	}
	return &LogStreamer{
		docker:      source,
		streams:     make(map[string]*LogStream),
		log:         log,
		maxEntries:  maxEntriesPerStream,
		subscribers: make(map[string]map[chan *v1.LogEntry]bool),
	}
}

func (ls *LogStreamer) getOrCreateStream(key string) *LogStream {
	ls.mu.Lock()
	defer ls.mu.Unlock()

	if stream, exists := ls.streams[key]; exists {
		return stream
	}
	stream := &LogStream{
		key:        key,
		logs:       make([]*v1.LogEntry, 0, ls.maxEntries),
		maxEntries: ls.maxEntries,
	}
	ls.streams[key] = stream
	return stream
}

// Number of recent log lines loaded into empty buffers
const seedTailLines = "500"

// Timeout for reading initial container log history
const seedTimeout = 5 * time.Second

// Starts streaming container logs for key
func (ls *LogStreamer) StartStreaming(key, containerID string) error {
	if key == "" || containerID == "" {
		return fmt.Errorf("log streaming requires a key and container ID")
	}

	stream := ls.getOrCreateStream(key)

	stream.mu.Lock()
	if stream.active && stream.containerID == containerID {
		loading := stream.seedDone
		stream.mu.Unlock()
		// Wait for initial history load before returning to callers
		if loading != nil {
			select {
			case <-loading:
			case <-time.After(seedTimeout):
			}
		}
		return nil
	}
	if stream.cancelFunc != nil {
		stream.cancelFunc()
	}
	ctx, cancel := context.WithCancel(context.Background())
	// Start from container boot time when switching containers
	newContainer := stream.containerID != containerID
	stream.containerID = containerID
	stream.cancelFunc = cancel
	stream.active = true
	stream.gen++
	gen := stream.gen
	seedTail := len(stream.logs) == 0
	var since time.Time
	if !seedTail && !newContainer {
		since = stream.logs[len(stream.logs)-1].Timestamp.AsTime().Add(time.Nanosecond)
	}
	var loading chan struct{}
	if seedTail {
		loading = make(chan struct{})
		stream.seedDone = loading
	}
	stream.mu.Unlock()

	// Seed history into buffer without broadcasting to live subscribers
	fromNow := false
	if seedTail {
		var seeded bool
		since, seeded = ls.seedBacklog(ctx, stream, containerID, gen)
		// Follow from tail zero if history seeding failed
		fromNow = !seeded
		stream.mu.Lock()
		if stream.seedDone == loading {
			stream.seedDone = nil
		}
		stream.mu.Unlock()
		close(loading)
	}

	go ls.streamLogs(ctx, stream, containerID, gen, since, fromNow)

	return nil
}

// Loads recent container history and returns last timestamp
func (ls *LogStreamer) seedBacklog(ctx context.Context, stream *LogStream, containerID string, gen int) (time.Time, bool) {
	seedCtx, cancel := context.WithTimeout(ctx, seedTimeout)
	defer cancel()

	inspect, err := ls.docker.ContainerInspect(seedCtx, containerID)
	if err != nil {
		return time.Time{}, false
	}
	options := container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       seedTailLines,
		Timestamps: true,
	}
	var last time.Time
	err = ls.readLines(seedCtx, containerID, inspect.Config.Tty, options, func(line string) bool {
		stamp, text := splitLogTimestamp(line)
		if stamp.IsZero() {
			stamp = last
		}
		if stamp.IsZero() {
			stamp = time.Now()
		}
		last = stamp
		entry := ls.newEntry(cleanLogLine(text, 0), stamp)
		if entry == nil {
			return false
		}
		stream.mu.Lock()
		defer stream.mu.Unlock()
		if stream.gen != gen {
			return true
		}
		stream.appendLocked(entry)
		return false
	})
	if err != nil || seedCtx.Err() != nil {
		ls.log.Debug("Log history for container %s is incomplete: %v", containerID, err)
		return time.Time{}, false
	}
	// Advance past last daemon timestamp to avoid duplicate lines
	if !last.IsZero() {
		return last.Add(time.Nanosecond), true
	}
	return time.Time{}, true
}

// Splits the RFC3339Nano timestamp prefix added by Docker
func splitLogTimestamp(line string) (time.Time, string) {
	stampText, rest, found := strings.Cut(line, " ")
	if !found {
		return time.Time{}, line
	}
	stamp, err := time.Parse(time.RFC3339Nano, stampText)
	if err != nil {
		return time.Time{}, line
	}
	return stamp, rest
}

// Follows container output and appends to the stream buffer
func (ls *LogStreamer) streamLogs(ctx context.Context, stream *LogStream, containerID string, gen int, since time.Time, fromNow bool) {
	defer func() {
		stream.mu.Lock()
		if stream.gen == gen {
			stream.active = false
		}
		stream.mu.Unlock()
	}()

	inspect, err := ls.docker.ContainerInspect(ctx, containerID)
	if err != nil {
		// Ignore errors caused by context cancellation
		if ctx.Err() == nil {
			ls.log.Error("Failed to inspect container %s: %v", containerID, err)
		}
		return
	}

	options := container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
		Timestamps: false,
	}
	if fromNow {
		// Follow only new lines when history seeding failed
		options.Tail = "0"
	} else {
		if since.IsZero() {
			// Start streaming from container StartedAt for fresh containers
			if started, perr := time.Parse(time.RFC3339Nano, inspect.State.StartedAt); perr == nil {
				since = started
			} else {
				since = time.Now()
			}
		}
		options.Since = since.Format(time.RFC3339Nano)
	}

	err = ls.readLines(ctx, containerID, inspect.Config.Tty, options, func(line string) bool {
		return ls.deliverLine(stream, gen, line)
	})
	if err != nil && ctx.Err() == nil {
		ls.log.Error("Failed to start log streaming for container %s: %v", containerID, err)
	}
}

// Streams container log lines until handle returns true
func (ls *LogStreamer) readLines(ctx context.Context, containerID string, tty bool, options container.LogsOptions, handle func(line string) bool) error {
	reader, err := ls.docker.ContainerLogs(ctx, containerID, options)
	if err != nil {
		return err
	}
	defer reader.Close()

	// Demultiplex stdout and stderr for non-TTY containers
	var logReader io.Reader = reader
	if !tty {
		pr, pw := io.Pipe()
		// Close pipe reader to unblock stdcopy on exit
		defer pr.Close()
		go func() {
			defer pw.Close()
			_, err := stdcopy.StdCopy(pw, pw, reader)
			if err != nil && err != io.EOF && err != io.ErrClosedPipe {
				ls.log.Error("Error demultiplexing logs for container %s: %v", containerID, err)
			}
		}()
		logReader = pr
	}

	lines := bufio.NewReaderSize(logReader, logReadBuffer)
	for {
		raw, dropped, err := readLogLine(lines)
		if len(raw) == 0 && err != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		line := string(raw)
		// Keep Docker timestamp prefix intact for history parsing
		if !options.Timestamps {
			line = cleanLogLine(line, dropped)
		} else if dropped > 0 {
			line += fmt.Sprintf(" [line truncated, %d more bytes]", dropped)
		}
		if handle(line) {
			return nil
		}
		if err != nil {
			return nil
		}
	}
}

// Strips carriage-return overwrites and appends truncation notice
func cleanLogLine(line string, dropped int64) string {
	// Strip trailing CR from CRLF terminal lines
	line = strings.TrimRight(line, "\r")
	// Keep only the final progress update after embedded CR
	if strings.Contains(line, "\r") {
		parts := strings.Split(line, "\r")
		line = parts[len(parts)-1]
	}
	if dropped > 0 {
		line += fmt.Sprintf(" [line truncated, %d more bytes]", dropped)
	}
	return line
}

// Reads a capped line and returns dropped byte count
func readLogLine(r *bufio.Reader) ([]byte, int64, error) {
	var line []byte
	var dropped int64
	for {
		chunk, err := r.ReadSlice('\n')
		if room := maxLogLineBytes - len(line); len(chunk) <= room {
			line = append(line, chunk...)
		} else {
			if room > 0 {
				line = append(line, chunk[:room]...)
			}
			dropped += int64(len(chunk) - max(room, 0))
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		// Strip trailing newline without counting it as dropped
		if n := len(line); n > 0 && line[n-1] == '\n' {
			line = line[:n-1]
		} else if err == nil && dropped > 0 {
			dropped--
		}
		return line, dropped, err
	}
}

// Parses a log line or returns nil when skipped
func (ls *LogStreamer) newEntry(line string, stamp time.Time) *v1.LogEntry {
	if ls.shouldFilterLine(line) {
		return nil
	}
	if line == "" {
		return nil
	}

	level := detectLevel(line)
	return &v1.LogEntry{
		Timestamp: timestamppb.New(stamp),
		Message:   line,
		Level:     level,
		Source:    "stdout",
		IsCommand: false,
		IsError:   level == "error" || level == "fatal",
	}
}

// Appends and broadcasts a line, returning true if superseded
func (ls *LogStreamer) deliverLine(stream *LogStream, gen int, line string) bool {
	entry := ls.newEntry(line, time.Now())
	if entry == nil {
		return false
	}

	stream.mu.Lock()
	if stream.gen != gen {
		// Stop if a newer stream replaced this generation
		stream.mu.Unlock()
		return true
	}
	stream.appendLocked(entry)
	stream.mu.Unlock()

	ls.broadcast(stream.key, entry)
	return false
}

// Appends an entry while holding stream mu
func (s *LogStream) appendLocked(entry *v1.LogEntry) {
	s.logs = append(s.logs, entry)
	if len(s.logs) > s.maxEntries {
		s.logs = s.logs[len(s.logs)-s.maxEntries:]
	}
}

// Matches log4j severity tokens in log prefixes
var levelPattern = regexp.MustCompile(`\[(?:[^\]]*[/ ])?(TRACE|DEBUG|INFO|WARN|WARNING|ERROR|FATAL)\]`)

// Matches discoruntime supervisor warn and error prefixes
var runtimeLevelPattern = regexp.MustCompile(`^\[discoruntime\] (WARN|ERROR)`)

// Extracts the severity level from a log line
func detectLevel(line string) string {
	// Inspect only the prefix to ignore chat messages
	head := line
	if len(head) > 96 {
		head = head[:96]
	}
	if m := runtimeLevelPattern.FindStringSubmatch(head); m != nil {
		return strings.ToLower(m[1])
	}
	if m := levelPattern.FindStringSubmatch(head); m != nil {
		if m[1] == "WARNING" {
			return "warn"
		}
		return strings.ToLower(m[1])
	}
	return "info"
}

// Reports whether a log line is RCON connection noise
func (ls *LogStreamer) shouldFilterLine(line string) bool {
	filters := []string{
		"Thread RCON Client",
		"[RCON Listener",
		"Rcon connection from",
	}

	for _, filter := range filters {
		if strings.Contains(line, filter) {
			return true
		}
	}

	return false
}

// Appends and broadcasts a panel setup log line
func (ls *LogStreamer) AddSystemEntry(key, message string) {
	stream := ls.getOrCreateStream(key)

	entry := &v1.LogEntry{
		Timestamp: timestamppb.New(time.Now()),
		Message:   "[setup] " + message,
		Level:     "info",
		Source:    "system",
		IsCommand: false,
		IsError:   false,
	}

	stream.mu.Lock()
	stream.appendLocked(entry)
	stream.mu.Unlock()

	ls.broadcast(key, entry)
}

// Records an executed console command in the stream
func (ls *LogStreamer) AddCommandEntry(key, command string, timestamp time.Time) {
	stream := ls.getOrCreateStream(key)

	// ANSI reset prefix prevents color bleed from prior output
	entry := &v1.LogEntry{
		Timestamp: timestamppb.New(timestamp),
		Message:   "\u001b[0m" + command,
		Level:     "debug",
		Source:    "command",
		IsCommand: true,
		IsError:   false,
	}

	stream.mu.Lock()
	stream.appendLocked(entry)
	stream.mu.Unlock()

	ls.broadcast(key, entry)
}

// Records console command output or failure in the stream
func (ls *LogStreamer) AddCommandOutput(key, output string, success bool, timestamp time.Time) {
	stream := ls.getOrCreateStream(key)

	var entries []*v1.LogEntry

	stream.mu.Lock()

	// Wrap output in ANSI resets to prevent color bleed
	if output != "" {
		output = "\u001b[0m" + output + "\u001b[0m"
		lines := strings.Split(strings.TrimSpace(output), "\n")
		for _, line := range lines {
			if line != "" {
				entry := &v1.LogEntry{
					Timestamp: timestamppb.New(timestamp),
					Message:   line,
					Level:     "debug",
					Source:    "command_output",
					IsCommand: false,
					IsError:   !success,
				}
				stream.appendLocked(entry)
				entries = append(entries, entry)
			}
		}
	} else if !success {
		entry := &v1.LogEntry{
			Timestamp: timestamppb.New(timestamp),
			Message:   "Command failed to execute",
			Level:     "error",
			Source:    "command_output",
			IsCommand: false,
			IsError:   true,
		}
		stream.appendLocked(entry)
		entries = append(entries, entry)
	}

	stream.mu.Unlock()

	for _, entry := range entries {
		ls.broadcast(key, entry)
	}
}

// Returns up to tail buffered log entries for key
func (ls *LogStreamer) GetLogs(key string, tail int) []*v1.LogEntry {
	ls.mu.RLock()
	stream, exists := ls.streams[key]
	ls.mu.RUnlock()

	if !exists {
		return []*v1.LogEntry{}
	}

	stream.mu.RLock()
	defer stream.mu.RUnlock()

	if tail <= 0 || tail > len(stream.logs) {
		result := make([]*v1.LogEntry, len(stream.logs))
		copy(result, stream.logs)
		return result
	}

	start := len(stream.logs) - tail
	result := make([]*v1.LogEntry, tail)
	copy(result, stream.logs[start:])
	return result
}

// Clears buffered log entries for key
func (ls *LogStreamer) ClearLogs(key string) {
	ls.mu.RLock()
	stream, exists := ls.streams[key]
	ls.mu.RUnlock()

	if exists {
		stream.mu.Lock()
		stream.logs = make([]*v1.LogEntry, 0, stream.maxEntries)
		stream.mu.Unlock()
	}
}

// Subscribes to live log entries for key
func (ls *LogStreamer) Subscribe(key string) chan *v1.LogEntry {
	ls.subMu.Lock()
	defer ls.subMu.Unlock()

	ch := make(chan *v1.LogEntry, 100)

	if ls.subscribers[key] == nil {
		ls.subscribers[key] = make(map[chan *v1.LogEntry]bool)
	}
	ls.subscribers[key][ch] = true

	return ch
}

// Removes and closes a subscriber channel for key
func (ls *LogStreamer) Unsubscribe(key string, ch chan *v1.LogEntry) {
	ls.subMu.Lock()
	defer ls.subMu.Unlock()

	if subs, ok := ls.subscribers[key]; ok {
		if _, exists := subs[ch]; !exists {
			return
		}
		delete(subs, ch)
		close(ch)
		if len(subs) == 0 {
			delete(ls.subscribers, key)
		}
	}
}

// Delivers a log entry to all active subscribers
func (ls *LogStreamer) broadcast(key string, entry *v1.LogEntry) {
	// Hold lock while sending to race-guard channel close
	ls.subMu.RLock()
	defer ls.subMu.RUnlock()

	for ch := range ls.subscribers[key] {
		select {
		case ch <- entry:
		default:
			// Drop entry if subscriber channel buffer is full
		}
	}
}
