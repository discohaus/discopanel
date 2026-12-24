package indexers

import (
	"context"
	"fmt"
	"sort"
	"sync"

	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"

	"github.com/discohaus/discopanel/pkg/hub"
)

// Synthetic indexer name for manually uploaded modpack archives
const ManualIndexer = "manual"

// Contract for modpack search and file indexers
type ModpackIndexer interface {
	// Searches modpacks and returns summary entries with total count
	SearchModpacks(ctx context.Context, query string, gameVersion string, modLoader string, offset, limit int) (*v1.SearchModpacksResponse, error)

	// Fetches full metadata for a single modpack
	GetModpack(ctx context.Context, modpackID string) (*v1.IndexedModpack, error)

	// Lists modpack files matching optional version and loader filters
	GetModpackFiles(ctx context.Context, modpackID string, gameVersion string, modLoader string) ([]*v1.IndexedModpackFile, error)

	// Returns the unique registered name of this indexer
	GetIndexerName() string
}

// Query parameters for locating jars providing a mod ID
type ModQuery struct {
	ModID     string
	McVersion string
	Loaders   []string // Compatible mod loaders
}

// Candidate mod jar for callers to verify
type ModCandidate struct {
	Origin   string // Display label for the source project
	FileName string
	URL      string
	HashAlgo string // Hash algorithm name or empty to skip verification
	HashSum  string
}

// Optional interface for finding individual mod jars by ID
type ModSourcer interface {
	SourceMod(ctx context.Context, q ModQuery) ([]ModCandidate, error)
}

// Creates a ModpackIndexer from an API key and user agent
type IndexerFactory func(apiKey string, userAgent string) ModpackIndexer

// Metadata registered for a modpack indexer
type IndexerInfo struct {
	Name                 string
	CredentialProperty   string               // Property key holding this indexer's API key
	ForceIncludeProperty string               // Property key holding protected file patterns
	PackSource           optionsv1.PackSource // Modpack platform served by this indexer
	RequestsPerSec       float64              // Requests per second (zero uses default)
	RequestBurst         int
}

// Option configuring registered indexer metadata
type IndexerOption func(*IndexerInfo)

// Sets the property key storing this indexer's API key
func WithCredentialProperty(key string) IndexerOption {
	return func(i *IndexerInfo) { i.CredentialProperty = key }
}

// Sets the property key for force-include file patterns
func WithForceIncludeProperty(key string) IndexerOption {
	return func(i *IndexerInfo) { i.ForceIncludeProperty = key }
}

// Sets the modpack platform served by this indexer
func WithPackSource(source optionsv1.PackSource) IndexerOption {
	return func(i *IndexerInfo) { i.PackSource = source }
}

// Sets rate limit and burst for upstream requests
func WithRequestRate(perSec float64, burst int) IndexerOption {
	return func(i *IndexerInfo) {
		i.RequestsPerSec = perSec
		i.RequestBurst = burst
	}
}

type indexerEntry struct {
	info    IndexerInfo
	factory IndexerFactory
}

var (
	registryMu sync.RWMutex
	registry   = make(map[string]indexerEntry)
)

// Registers an IndexerFactory under a given name
func RegisterIndexer(name string, factory IndexerFactory, opts ...IndexerOption) {
	info := IndexerInfo{Name: name}
	for _, opt := range opts {
		opt(&info)
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[name] = indexerEntry{info: info, factory: factory}
}

// Creates a ModpackIndexer by name from the registry
func NewIndexer(name string, apiKey string, userAgent string) (ModpackIndexer, error) {
	registryMu.RLock()
	entry, ok := registry[name]
	registryMu.RUnlock()
	if entry.factory == nil || !ok {
		return nil, fmt.Errorf("unknown indexer: %s", name)
	}
	return entry.factory(apiKey, userAgent), nil
}

// Reports whether this indexer requires a local API key
func CredentialRequired(info IndexerInfo) bool {
	return info.CredentialProperty != "" && !hub.IndexEnabled()
}

// Looks up registered metadata for an indexer by name
func LookupIndexer(name string) (IndexerInfo, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	entry, ok := registry[name]
	return entry.info, ok
}

// Returns the PackSource associated with an indexer name
func PackSourceFor(indexer string) optionsv1.PackSource {
	if indexer == ManualIndexer {
		return optionsv1.PackSource_PACK_SOURCE_ZIP
	}
	if info, ok := LookupIndexer(indexer); ok {
		return info.PackSource
	}
	return optionsv1.PackSource_PACK_SOURCE_UNSPECIFIED
}

// Sorts indexers matching source ahead of others
func OrderByPackSource(infos []IndexerInfo, source optionsv1.PackSource) []IndexerInfo {
	none := optionsv1.PackSource_PACK_SOURCE_UNSPECIFIED
	out := make([]IndexerInfo, 0, len(infos))
	for _, info := range infos {
		if source != none && info.PackSource == source {
			out = append(out, info)
		}
	}
	for _, info := range infos {
		if source == none || info.PackSource != source {
			out = append(out, info)
		}
	}
	return out
}

// Returns all registered indexers sorted by name
func Indexers() []IndexerInfo {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]IndexerInfo, 0, len(registry))
	for _, entry := range registry {
		out = append(out, entry.info)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}
