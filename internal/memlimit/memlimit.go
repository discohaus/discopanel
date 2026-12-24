// Configures Go memory limit from settings or cgroups
package memlimit

import (
	"bufio"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/discohaus/discopanel/pkg/config"
)

// Fraction of cgroup memory limit allocated to Go
const cgroupRatio = 0.9

// Threshold above which cgroup v1 values mean unlimited
const unlimitedFloor = int64(1) << 60

// Origin of the resolved memory limit
const (
	SourceConfig = "config"
	SourceEnv    = "GOMEMLIMIT"
	SourceCgroup = "cgroup"
	SourceNone   = "none"
)

// Resolved Go memory limit where zero means disabled
type Limit struct {
	Bytes  int64
	Source string
}

// Filesystem paths and env lookup for limit resolution
type Paths struct {
	CgroupRoot string
	ProcCgroup string
	Getenv     func(string) string
}

// Default Linux cgroup paths and environment lookup
func DefaultPaths() Paths {
	return Paths{CgroupRoot: "/sys/fs/cgroup", ProcCgroup: "/proc/self/cgroup", Getenv: os.Getenv}
}

// Resolves memory limit from config, GOMEMLIMIT, or cgroup
func Resolve(setting string, paths Paths) (Limit, error) {
	mode, bytes, err := config.ParseMemoryLimit(setting)
	if err != nil {
		return Limit{}, err
	}
	switch mode {
	case config.MemoryLimitOff:
		return Limit{Source: SourceConfig}, nil
	case config.MemoryLimitFixed:
		return Limit{Bytes: bytes, Source: SourceConfig}, nil
	}
	if paths.Getenv(SourceEnv) != "" {
		return Limit{Bytes: runtimeLimit(), Source: SourceEnv}, nil
	}
	if limit, ok := cgroupLimit(paths.CgroupRoot, paths.ProcCgroup); ok {
		return Limit{Bytes: int64(float64(limit) * cgroupRatio), Source: SourceCgroup}, nil
	}
	return Limit{Source: SourceNone}, nil
}

// Returns current Go memory limit or zero if unlimited
func runtimeLimit() int64 {
	current := debug.SetMemoryLimit(-1)
	if current == math.MaxInt64 {
		return 0
	}
	return current
}

// Applies resolved memory limit to the Go runtime
func Apply(limit Limit) {
	if limit.Bytes > 0 && limit.Source != SourceEnv {
		debug.SetMemoryLimit(limit.Bytes)
	}
}

// Returns lowest memory limit across process cgroup hierarchy
func cgroupLimit(root, procCgroup string) (int64, bool) {
	file, err := os.Open(procCgroup)
	if err != nil {
		return 0, false
	}
	defer file.Close()

	best := int64(math.MaxInt64)
	found := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		parts := strings.SplitN(scanner.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		var base, name string
		switch {
		case parts[0] == "0" && parts[1] == "":
			base, name = root, "memory.max"
		case hasController(parts[1], "memory"):
			base, name = filepath.Join(root, "memory"), "memory.limit_in_bytes"
		default:
			continue
		}
		for _, dir := range ancestors(parts[2]) {
			limit, ok := readLimit(filepath.Join(base, dir, name))
			if ok && limit < best {
				best, found = limit, true
			}
		}
	}
	return best, found
}

// Reports whether cgroup v1 list contains a controller
func hasController(list, want string) bool {
	for _, c := range strings.Split(list, ",") {
		if c == want {
			return true
		}
	}
	return false
}

// Returns cgroup path and all ancestor directories
func ancestors(path string) []string {
	path = filepath.Clean("/" + path)
	var out []string
	for {
		out = append(out, path)
		if path == "/" {
			return out
		}
		path = filepath.Dir(path)
	}
}

// Reads numeric cgroup limit file ignoring unlimited values
func readLimit(path string) (int64, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	text := strings.TrimSpace(string(data))
	if text == "max" || text == "" {
		return 0, false
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value <= 0 || value >= unlimitedFloor {
		return 0, false
	}
	return value, true
}
