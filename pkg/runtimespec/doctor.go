package runtimespec

import (
	"os"
	"path/filepath"
	"slices"

	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Filename storing DoctorState protojson on disk
const DoctorFileName = "doctor.json"

// Returns deduplication key using mod ID for installs
func ActionKey(a *v1.DoctorAction) string {
	if a.Kind == v1.DoctorActionKind_DOCTOR_ACTION_KIND_INSTALL {
		return a.Kind.String() + ":" + a.ModId
	}
	return a.Kind.String() + ":" + a.File
}

func HasTried(inc *v1.DoctorIncident, key string) bool {
	return slices.Contains(inc.Tried, key)
}

func MarkTried(inc *v1.DoctorIncident, key string) {
	if !HasTried(inc, key) {
		inc.Tried = append(inc.Tried, key)
	}
}

// Counts active non-reverted disable actions in an incident
func DisabledCount(inc *v1.DoctorIncident) int {
	n := 0
	for _, a := range inc.Actions {
		if a.Kind == v1.DoctorActionKind_DOCTOR_ACTION_KIND_DISABLE && !a.Reverted {
			n++
		}
	}
	return n
}

// Returns the most recent timestamp in an incident
func LastActivity(inc *v1.DoctorIncident) *timestamppb.Timestamp {
	last := inc.OpenedAt
	for _, a := range inc.Actions {
		if a.AppliedAt != nil && (last == nil || a.AppliedAt.AsTime().After(last.AsTime())) {
			last = a.AppliedAt
		}
	}
	return last
}

// Returns files currently disabled by an active doctor incident
func IncidentHeldFiles(dataPath string) []string {
	j := LoadDoctor(dataPath)
	if j.Incident == nil {
		return nil
	}
	var files []string
	for _, a := range j.Incident.Actions {
		if a.Reverted || a.File == "" {
			continue
		}
		switch a.Kind {
		case v1.DoctorActionKind_DOCTOR_ACTION_KIND_DISABLE:
			files = append(files, a.File)
		case v1.DoctorActionKind_DOCTOR_ACTION_KIND_DISABLE_PACK:
			files = append(files, filepath.Base(a.File))
		}
	}
	return files
}

// Returns files permanently excluded by the crash doctor
func DoctorExcludes(dataPath string) []string {
	return LoadDoctor(dataPath).Excludes
}

func DoctorPath(dataPath string) string {
	return filepath.Join(dataPath, StateDir, DoctorFileName)
}

func LoadDoctor(dataPath string) *v1.DoctorState {
	data, err := os.ReadFile(DoctorPath(dataPath))
	if err != nil {
		return &v1.DoctorState{Version: 1}
	}
	var s v1.DoctorState
	if protojson.Unmarshal(data, &s) != nil {
		return &v1.DoctorState{Version: 1}
	}
	return &s
}

func SaveDoctor(dataPath string, s *v1.DoctorState) error {
	if err := os.MkdirAll(filepath.Join(dataPath, StateDir), 0755); err != nil {
		return err
	}
	data, err := protojson.Marshal(s)
	if err != nil {
		return err
	}
	return os.WriteFile(DoctorPath(dataPath), data, 0644)
}

// Filename storing PerformanceFinding protojson entries on disk
const FindingsFileName = "findings.json"

func findingsPath(dataPath string) string {
	return filepath.Join(dataPath, StateDir, FindingsFileName)
}

// Reads published performance findings or returns empty slice
func ReadFindings(dataPath string) []*v1.PerformanceFinding {
	return readProtoList(findingsPath(dataPath), func() *v1.PerformanceFinding { return &v1.PerformanceFinding{} })
}

// Writes current performance findings for a server
func WriteFindings(dataPath string, findings []*v1.PerformanceFinding) error {
	if err := os.MkdirAll(filepath.Join(dataPath, StateDir), 0755); err != nil {
		return err
	}
	data, err := marshalProtoList(findings)
	if err != nil {
		return err
	}
	return os.WriteFile(findingsPath(dataPath), data, 0644)
}
