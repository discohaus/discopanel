package db

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/minecraft"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/discohaus/discopanel/pkg/runtimespec"
	"github.com/go-viper/mapstructure/v2"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

const MinecraftDefaultPort = 25565

// Returns Docker container name for a module ID
func ModuleContainerName(moduleID string) string {
	return "discopanel-module-" + moduleID
}

// Returns host data directory for a module
func ModuleDataDir(dataDir, moduleID string) string {
	return filepath.Join(dataDir, "modules", moduleID)
}

// Returns internal container listen port for a server
func InContainerPort(s *v1.Server) int {
	if len(s.ProxyHostnames) > 0 {
		return MinecraftDefaultPort
	}
	return int(s.Port)
}

// Populates transient proxy port from listener records
func (s *Store) HydrateProxyPorts(ctx context.Context, servers ...*v1.Server) error {
	needed := false
	for _, server := range servers {
		if server != nil && server.ProxyListenerId != "" {
			needed = true
			break
		}
	}
	if !needed {
		return nil
	}
	listeners, err := s.ListProxyListeners(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]int32, len(listeners))
	for _, l := range listeners {
		byID[l.Id] = l.Port
	}
	for _, server := range servers {
		if server == nil {
			continue
		}
		if len(server.ProxyHostnames) > 0 {
			server.ProxyPort = byID[server.ProxyListenerId]
		} else {
			server.ProxyPort = 0
		}
	}
	return nil
}

// Collects force-include patterns across all modpack platforms
func ForceIncludePatterns(cfg *v1.ServerProperties) []string {
	if cfg == nil {
		return nil
	}
	var out []string
	for _, field := range []*string{cfg.CfForceIncludeMods, cfg.ModrinthForceIncludeFiles} {
		if field != nil {
			out = append(out, minecraft.SplitPatterns(*field)...)
		}
	}
	return out
}

type Store struct {
	db    *gorm.DB
	cfg   *config.Config
	drift []string

	// Order final handshake checks and session attachment with token changes.
	agentMu         sync.Mutex
	disconnectAgent func(string)
}

// Max bind variables allowed per SQLite statement
const sqliteMaxVariables = 32766

// Calculates safe batch insert size for widest model
func createBatchSize() (int, error) {
	widest := 0
	cache := &sync.Map{}
	for _, model := range v1.AllModels() {
		parsed, err := schema.Parse(model, cache, schema.NamingStrategy{})
		if err != nil {
			return 0, fmt.Errorf("failed to size insert batches: %w", err)
		}
		widest = max(widest, len(parsed.DBNames))
	}
	if widest == 0 {
		return 0, errors.New("no tables to size insert batches")
	}
	return sqliteMaxVariables / widest, nil
}

func NewSQLiteStore(cfg *config.Config) (*Store, error) {
	dsn := cfg.Database.Path
	// Enable WAL and busy timeout to reduce lock errors
	if dsn != ":memory:" {
		pragmas := "_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL&_foreign_keys=on"
		if strings.Contains(dsn, "?") {
			dsn += "&" + pragmas
		} else {
			dsn += "?" + pragmas
		}
	}
	batch, err := createBatchSize()
	if err != nil {
		return nil, err
	}
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:          logger.Default.LogMode(logger.Silent),
		CreateBatchSize: batch,
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get database handle: %w", err)
	}

	if cfg.Database.MaxConnections > 0 {
		sqlDB.SetMaxOpenConns(cfg.Database.MaxConnections)
	}
	if cfg.Database.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.Database.MaxIdleConns)
	}
	if cfg.Database.ConnMaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(time.Duration(cfg.Database.ConnMaxLifetime) * time.Second)
	}

	store := &Store{db: db, cfg: cfg}

	if err := store.migrate(context.Background()); err != nil {
		return nil, fmt.Errorf("failed to migrate database: %w", err)
	}
	// Revoke credentials left by older versions, before agents can reconnect.
	disabled := db.Model(&v1.ServerProperties{}).Select("server_id").Where("enable_agent = ?", false)
	if err := db.Model(&v1.Server{}).Where("agent_token_hash != '' AND id IN (?)", disabled).UpdateColumn("agent_token_hash", "").Error; err != nil {
		return nil, fmt.Errorf("failed to revoke disabled agents: %w", err)
	}
	for _, seed := range []func() error{
		store.SeedSystemRoles,
		store.SeedGlobalSettings,
	} {
		if err := seed(); err != nil {
			return nil, fmt.Errorf("seed failed: %w", err)
		}
	}

	return store, nil
}

func (s *Store) DB() *gorm.DB {
	return s.db
}

// Returns schema differences detected during startup
func (s *Store) SchemaDrift() []string {
	return s.drift
}

func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Creates server and initializes synced properties row
func (s *Store) CreateServer(ctx context.Context, server *v1.Server) error {
	err := s.db.WithContext(ctx).Create(server).Error
	if err != nil {
		return fmt.Errorf("failed to create server: %w", err)
	}
	return s.SyncServerPropertiesWithServer(ctx, server)
}

// Saves server and syncs its properties row
func (s *Store) UpdateServer(ctx context.Context, server *v1.Server) error {
	if err := s.db.WithContext(ctx).Omit("AgentTokenHash").Save(server).Error; err != nil {
		return err
	}
	return s.SyncServerPropertiesWithServer(ctx, server)
}

// OnAgentTokenChange registers the session invalidator used after a successful commit.
func (s *Store) OnAgentTokenChange(disconnect func(string)) {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	s.disconnectAgent = disconnect
}

// WithAgentToken rechecks credentials after the unbounded wait for the hello.
// A concurrent revocation either runs first or disconnects the attached session.
func (s *Store) WithAgentToken(ctx context.Context, hash string, attach func(*v1.Server)) error {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	server, err := s.GetServerByAgentTokenHash(ctx, hash)
	if err != nil {
		return err
	}
	attach(server)
	return nil
}

// SetAgentTokenHash rotates or revokes the token. A stale provisioning run
// must never issue a fresh token after a concurrent disable.
func (s *Store) SetAgentTokenHash(ctx context.Context, id, hash string) error {
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	q := s.db.WithContext(ctx).Model(&v1.Server{}).Where("id = ?", id)
	if hash != "" {
		q = q.Where("NOT EXISTS (SELECT 1 FROM server_properties WHERE server_id = ? AND enable_agent = false)", id)
	}
	res := q.UpdateColumn("agent_token_hash", hash)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return errors.New("server missing or agent disabled")
	}
	if s.disconnectAgent != nil {
		s.disconnectAgent(id)
	}
	return nil
}

// Commit the disable and revocation together, including for stopped servers.
func (s *Store) UpdateServerProperties(ctx context.Context, row *v1.ServerProperties) error {
	db := s.db.WithContext(ctx)
	if row.ServerId == GlobalSettingsID || row.EnableAgent == nil || *row.EnableAgent {
		return db.Omit(clause.Associations).Save(row).Error
	}
	s.agentMu.Lock()
	defer s.agentMu.Unlock()
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit(clause.Associations).Save(row).Error; err != nil {
			return err
		}
		return tx.Model(&v1.Server{}).Where("id = ?", row.ServerId).UpdateColumn("agent_token_hash", "").Error
	})
	if err == nil && s.disconnectAgent != nil {
		s.disconnectAgent(row.ServerId)
	}
	return err
}

// Deletes server and all child rows in a transaction
func (s *Store) DeleteServer(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("id IN (?)", tx.Model(&v1.Module{}).Select("token_id").Where("server_id = ? AND token_id != ''", id)).Delete(&v1.ApiToken{}).Error; err != nil {
			return err
		}
		for _, child := range []any{
			&v1.TaskExecution{},
			&v1.ScheduledTask{},
			&v1.Module{},
			&v1.Mod{},
			&v1.ServerProperties{},
			&v1.MetricsSample{},
			&v1.ServerAction{},
			&v1.FindingDismissal{},
		} {
			if err := tx.Where("server_id = ?", id).Delete(child).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&v1.Server{}, "id = ?", id).Error
	})
}

// Returns ordered metrics samples with optional time bucketing
func (s *Store) GetMetricsHistory(ctx context.Context, serverID string, from, to time.Time, bucketSeconds, rawSeconds int) ([]*v1.MetricsSample, error) {
	if bucketSeconds > 0 {
		// Default sample interval when caller omits it
		if rawSeconds <= 0 {
			rawSeconds = 30
		}
		return s.bucketedMetricsHistory(ctx, serverID, from, to, int64(bucketSeconds), rawSeconds)
	}
	var samples []*v1.MetricsSample
	err := s.db.WithContext(ctx).
		Where("server_id = ? AND timestamp >= ? AND timestamp <= ?",
			serverID, from.UTC(), to.UTC()).
		Order("timestamp ASC").
		Find(&samples).Error
	return samples, err
}

// Aggregated metrics row returned by bucketed history query
type metricsBucketRow struct {
	ServerID         string  `gorm:"column:server_id"`
	BucketStart      int64   `gorm:"column:bucket_start"`
	Tps              float64 `gorm:"column:tps"`
	Mspt             float64 `gorm:"column:mspt"`
	Players          int32   `gorm:"column:players"`
	CpuPercent       float64 `gorm:"column:cpu_percent"`
	MemoryMb         float64 `gorm:"column:memory_mb"`
	DiskBytes        int64   `gorm:"column:disk_bytes"`
	HeapUsedMb       float64 `gorm:"column:heap_used_mb"`
	ProxyActiveConns int64   `gorm:"column:proxy_active_conns"`
	ProxyBytesIn     int64   `gorm:"column:proxy_bytes_in"`
	ProxyBytesOut    int64   `gorm:"column:proxy_bytes_out"`
	ProxyLogins      int64   `gorm:"column:proxy_logins"`
	GcPauseCount     int64   `gorm:"column:gc_pause_count"`
	GcPauseTotalMs   float64 `gorm:"column:gc_pause_total_ms"`
	GcPauseMaxMs     float64 `gorm:"column:gc_pause_max_ms"`
}

// Aggregates metrics into time buckets weighted by sample duration
func (s *Store) bucketedMetricsHistory(ctx context.Context, serverID string, from, to time.Time, bucket int64, rawSeconds int) ([]*v1.MetricsSample, error) {
	const query = `
SELECT server_id,
       (CAST(strftime('%s', timestamp) AS INTEGER) / ?) * ? AS bucket_start,
       SUM(tps * w) / SUM(w) AS tps,
       SUM(mspt * w) / SUM(w) AS mspt,
       MAX(players) AS players,
       SUM(cpu_percent * w) / SUM(w) AS cpu_percent,
       SUM(memory_mb * w) / SUM(w) AS memory_mb,
       MAX(disk_bytes) AS disk_bytes,
       SUM(heap_used_mb * w) / SUM(w) AS heap_used_mb,
       MAX(proxy_active_conns) AS proxy_active_conns,
       SUM(proxy_bytes_in) AS proxy_bytes_in,
       SUM(proxy_bytes_out) AS proxy_bytes_out,
       SUM(proxy_logins) AS proxy_logins,
       SUM(gc_pause_count) AS gc_pause_count,
       SUM(gc_pause_total_ms) AS gc_pause_total_ms,
       MAX(gc_pause_max_ms) AS gc_pause_max_ms
FROM (
  SELECT *, CASE WHEN resolution > 0 THEN resolution ELSE ? END AS w
  FROM metrics_samples
  WHERE server_id = ? AND timestamp >= ? AND timestamp <= ?
)
GROUP BY server_id, bucket_start
ORDER BY bucket_start ASC`
	var rows []metricsBucketRow
	if err := s.db.WithContext(ctx).Raw(query, bucket, bucket, rawSeconds, serverID, from.UTC(), to.UTC()).Scan(&rows).Error; err != nil {
		return nil, err
	}
	samples := make([]*v1.MetricsSample, 0, len(rows))
	for _, r := range rows {
		samples = append(samples, &v1.MetricsSample{
			ServerId:         r.ServerID,
			Resolution:       int32(bucket),
			Timestamp:        timestamppb.New(time.Unix(r.BucketStart, 0).UTC()),
			Tps:              r.Tps,
			Mspt:             r.Mspt,
			Players:          r.Players,
			CpuPercent:       r.CpuPercent,
			MemoryMb:         r.MemoryMb,
			DiskBytes:        r.DiskBytes,
			HeapUsedMb:       r.HeapUsedMb,
			ProxyActiveConns: r.ProxyActiveConns,
			ProxyBytesIn:     r.ProxyBytesIn,
			ProxyBytesOut:    r.ProxyBytesOut,
			ProxyLogins:      r.ProxyLogins,
			GcPauseCount:     r.GcPauseCount,
			GcPauseTotalMs:   r.GcPauseTotalMs,
			GcPauseMaxMs:     r.GcPauseMaxMs,
		})
	}
	return samples, nil
}

// Rolls up old raw metrics into coarser time buckets
func (s *Store) RollupMetricsSamples(ctx context.Context, olderThan time.Time, bucketSeconds int) error {
	if bucketSeconds <= 0 {
		return nil
	}
	// Align cutoff to bucket boundary so reruns stay idempotent
	bucket := int64(bucketSeconds)
	cutoff := time.Unix(olderThan.Unix()/bucket*bucket, 0).UTC()
	var raw []*v1.MetricsSample // Read immutable rows before opening write transaction
	if err := s.db.WithContext(ctx).Where("resolution = 0 AND timestamp < ?", cutoff).Find(&raw).Error; err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	rolled := rollupSamples(raw, bucket, 1)
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&rolled).Error; err != nil {
			return err
		}
		return tx.Where("resolution = 0 AND timestamp < ?", cutoff).
			Delete(&v1.MetricsSample{}).Error
	})
}

// Aggregates samples into duration-weighted time buckets
func rollupSamples(samples []*v1.MetricsSample, bucket int64, rawSeconds int) []*v1.MetricsSample {
	index := make(map[string]*v1.MetricsSample)
	weights := make(map[*v1.MetricsSample]float64)
	var rolled []*v1.MetricsSample
	for _, r := range samples {
		start := r.Timestamp.AsTime().Unix() / bucket * bucket
		key := fmt.Sprintf("%s/%d", r.ServerId, start)
		agg := index[key]
		if agg == nil {
			agg = &v1.MetricsSample{
				ServerId:   r.ServerId,
				Resolution: int32(bucket),
				Timestamp:  timestamppb.New(time.Unix(start, 0).UTC()),
			}
			index[key] = agg
			rolled = append(rolled, agg)
		}
		w := float64(rawSeconds)
		if r.Resolution > 0 {
			w = float64(r.Resolution)
		}
		agg.Tps += r.Tps * w
		agg.Mspt += r.Mspt * w
		agg.CpuPercent += r.CpuPercent * w
		agg.MemoryMb += r.MemoryMb * w
		agg.HeapUsedMb += r.HeapUsedMb * w
		agg.Players = max(agg.Players, r.Players)
		agg.DiskBytes = max(agg.DiskBytes, r.DiskBytes)
		agg.ProxyActiveConns = max(agg.ProxyActiveConns, r.ProxyActiveConns)
		agg.ProxyBytesIn += r.ProxyBytesIn
		agg.ProxyBytesOut += r.ProxyBytesOut
		agg.ProxyLogins += r.ProxyLogins
		agg.GcPauseCount += r.GcPauseCount
		agg.GcPauseTotalMs += r.GcPauseTotalMs
		agg.GcPauseMaxMs = max(agg.GcPauseMaxMs, r.GcPauseMaxMs)
		weights[agg] += w
	}
	for _, agg := range rolled {
		w := weights[agg]
		agg.Tps /= w
		agg.Mspt /= w
		agg.CpuPercent /= w
		agg.MemoryMb /= w
		agg.HeapUsedMb /= w
	}
	slices.SortFunc(rolled, func(a, b *v1.MetricsSample) int {
		return a.Timestamp.AsTime().Compare(b.Timestamp.AsTime())
	})
	return rolled
}

// Clears all ephemeral property fields
func (s *Store) ClearEphemeralPropertyFields(ctx context.Context, serverID string) error {
	config, err := s.GetServerProperties(ctx, serverID)
	if err != nil {
		return err
	}
	config.ForceProvision = nil
	return s.UpdateServerProperties(ctx, config)
}

// Syncs managed ServerProperties fields from Server settings
func (s *Store) SyncServerPropertiesWithServer(ctx context.Context, server *v1.Server) error {
	config, err := s.GetServerProperties(ctx, server.Id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			config = s.CreateDefaultServerProperties(server.Id)
		} else {
			return err
		}
	}

	int32Ptr := func(i int32) *int32 { return &i }
	config.ServerPort = int32Ptr(int32(InContainerPort(server)))
	config.MaxPlayers = int32Ptr(server.MaxPlayers)
	runtimespec.SyncPropertiesMemory(config, server)

	return s.UpdateServerProperties(ctx, config)
}

func (s *Store) CreateDefaultServerProperties(serverID string) *v1.ServerProperties {
	boolPtr := func(b bool) *bool { return &b }
	stringPtr := func(s string) *string { return &s }
	int32Ptr := func(i int32) *int32 { return &i }

	config := &v1.ServerProperties{
		Id:           serverID + "-config",
		ServerId:     serverID,
		Eula:         stringPtr("TRUE"),
		EnableRcon:   boolPtr(true),
		RconPassword: stringPtr(generateRCONPassword()),
		RconPort:     int32Ptr(25575),
		Difficulty:   stringPtr("easy"),
		Mode:         stringPtr("survival"),
		MaxPlayers:   int32Ptr(20),
	}

	// Avoid recursion when creating global settings
	if serverID == GlobalSettingsID {
		seedAnnotationDefaults(config)
		return config
	}

	// Inherit non-nil defaults from global settings
	var globalSettings v1.ServerProperties
	err := s.db.Where("id = ?", GlobalSettingsID).First(&globalSettings).Error
	if err == nil {
		globalValue := reflect.ValueOf(&globalSettings).Elem()
		configValue := reflect.ValueOf(config).Elem()
		configType := configValue.Type()

		for i := 0; i < configType.NumField(); i++ {
			field := configType.Field(i)
			if field.PkgPath != "" {
				continue
			}
			// Never inherit per-server fields from global settings
			if field.Name == "Id" || field.Name == "ServerId" || field.Name == "UpdatedAt" ||
				field.Name == "RconPassword" ||
				field.Name == "InitMemory" || field.Name == "MaxMemory" || field.Name == "ServerPort" ||
				field.Name == "MaxPlayers" {
				continue
			}

			globalField := globalValue.FieldByName(field.Name)
			if globalField.IsValid() && globalField.Kind() == reflect.Pointer && !globalField.IsNil() {
				configValue.Field(i).Set(globalField)
			}
		}
	}

	return config
}

// Populates unset fields from protobuf default annotations
func seedAnnotationDefaults(config *v1.ServerProperties) {
	m := config.ProtoReflect()
	for _, p := range protometa.Props(m.Descriptor()) {
		if p.Meta.DefaultValue == "" || p.Meta.Ephemeral {
			continue
		}
		if m.Has(p.Field) {
			continue
		}
		_ = protometa.SetScalarString(m, p.Field, p.Meta.DefaultValue)
	}
}

const rconPasswordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// Generates a random 24-character RCON password
func generateRCONPassword() string {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return ""
	}
	out := make([]byte, len(raw))
	for i, b := range raw {
		out[i] = rconPasswordAlphabet[int(b)%len(rconPasswordAlphabet)]
	}
	return string(out)
}

// Searches indexed modpacks with optional filters and pagination
func (s *Store) SearchIndexedModpacks(ctx context.Context, query string, gameVersion string, modLoader string, indexer string, offset, limit int) ([]*v1.IndexedModpack, int64, error) {
	db := s.db.WithContext(ctx).Model(&v1.IndexedModpack{})

	if query != "" {
		db = db.Where("name LIKE ? OR summary LIKE ?", "%"+query+"%", "%"+query+"%")
	}

	if gameVersion != "" {
		db = db.Where("game_versions LIKE ?", "%"+gameVersion+"%")
	}

	if modLoader != "" {
		db = db.Where("mod_loaders LIKE ?", "%"+modLoader+"%")
	}

	if indexer != "" {
		db = db.Where("indexer = ?", indexer)
	}

	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var modpacks []*v1.IndexedModpack
	err := db.Order("download_count DESC").
		Offset(offset).
		Limit(limit).
		Find(&modpacks).Error

	return modpacks, total, err
}

// Finds servers referencing the given modpack
func (s *Store) CheckModpackInUse(ctx context.Context, modpackID string) ([]*v1.Server, error) {
	var servers []*v1.Server
	var configs []*v1.ServerProperties

	// Match staged archive paths and legacy manual slugs
	stagedZip := "/data/modpack-" + modpackID + ".%"
	legacySlug := "manual-" + modpackID

	if err := s.db.WithContext(ctx).Where("cf_modpack_zip LIKE ? OR cf_slug = ?", stagedZip, legacySlug).Find(&configs).Error; err != nil {
		return nil, err
	}

	q := s.db.WithContext(ctx).Where("modpack_id = ?", modpackID)
	if len(configs) > 0 {
		serverIDs := make([]string, 0, len(configs))
		for _, config := range configs {
			serverIDs = append(serverIDs, config.ServerId)
		}
		q = q.Or("id IN ?", serverIDs)
	}
	if err := q.Find(&servers).Error; err != nil {
		return nil, err
	}

	return servers, nil
}

// Finds indexed modpack by slug or upstream ID
func (s *Store) FindIndexedModpack(ctx context.Context, indexerNames []string, ref string) (*v1.IndexedModpack, error) {
	if len(indexerNames) == 0 || ref == "" {
		return nil, nil
	}
	var row v1.IndexedModpack
	err := s.db.WithContext(ctx).Where("indexer IN ? AND (slug = ? OR indexer_id = ?)", indexerNames, ref, ref).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// Reads an indexer credential from global settings
func (s *Store) IndexerCredential(ctx context.Context, property string) (string, error) {
	global, _, err := s.GetGlobalSettings(ctx)
	if err != nil {
		return "", err
	}
	if global == nil {
		return "", nil
	}
	m := global.ProtoReflect()
	fd := m.Descriptor().Fields().ByJSONName(property)
	if fd == nil {
		return "", nil
	}
	value, _ := protometa.ScalarString(m, fd)
	return value, nil
}

// Returns favorited modpack IDs as a set
func (s *Store) FavoriteModpackIDs(ctx context.Context) (map[string]bool, error) {
	var ids []string
	if err := s.db.WithContext(ctx).Model(&v1.ModpackFavorite{}).Pluck("modpack_id", &ids).Error; err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set, nil
}

// Returns indexed modpack counts grouped by indexer
func (s *Store) CountIndexedModpacksByIndexer(ctx context.Context) (map[string]int64, error) {
	var rows []struct {
		Indexer string
		Count   int64
	}
	if err := s.db.WithContext(ctx).Model(&v1.IndexedModpack{}).
		Select("indexer, COUNT(*) as count").Group("indexer").Scan(&rows).Error; err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(rows))
	for _, r := range rows {
		counts[r.Indexer] = r.Count
	}
	return counts, nil
}

// Record ID used for global server defaults
const GlobalSettingsID = "global-settings"

func (s *Store) GetGlobalSettings(ctx context.Context) (*v1.ServerProperties, bool, error) {
	var config v1.ServerProperties
	isNew := false
	err := s.db.WithContext(ctx).Where("id = ?", GlobalSettingsID).First(&config).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Insert empty global settings record
			created := &v1.ServerProperties{
				Id:       GlobalSettingsID,
				ServerId: GlobalSettingsID,
			}
			if err := s.db.WithContext(ctx).Create(created).Error; err != nil {
				return nil, isNew, err
			}

			isNew = true
			return created, isNew, nil
		}
		return nil, isNew, err
	}
	return &config, isNew, nil
}

func (s *Store) UpdateGlobalSettings(ctx context.Context, config *v1.ServerProperties) error {
	config.Id = GlobalSettingsID
	config.ServerId = GlobalSettingsID
	return s.UpdateServerProperties(ctx, config)
}

func (s *Store) SeedGlobalSettings() error {
	ctx := context.Background()
	_, isNew, err := s.GetGlobalSettings(ctx)
	if err != nil {
		return err
	}
	if isNew || s.cfg.Minecraft.ResetGlobal {
		gc := s.CreateDefaultServerProperties(GlobalSettingsID)
		if len(s.cfg.Minecraft.GlobalConfig) > 0 {
			if err := mapstructure.WeakDecode(s.cfg.Minecraft.GlobalConfig, gc); err != nil {
				return fmt.Errorf("invalid minecraft.global_config: %w", err)
			}
		}
		return s.UpdateGlobalSettings(ctx, gc)
	}
	return nil
}

// Returns singleton proxy config or defaults if missing
func (s *Store) GetProxyConfig(ctx context.Context) (*v1.ProxyConfig, bool, error) {
	var config v1.ProxyConfig
	err := s.db.WithContext(ctx).First(&config).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &v1.ProxyConfig{
				Id:          "default",
				Enabled:     s.cfg.Proxy.Enabled,
				CatchAll:    false,
				Lobby:       false,
				LobbyOnline: true,
			}, true, nil
		}
		return nil, false, err
	}
	return &config, false, nil
}

// Saves singleton proxy configuration
func (s *Store) SaveProxyConfig(ctx context.Context, config *v1.ProxyConfig) error {
	if config.Id == "" {
		config.Id = "default"
	}
	return s.UpdateProxyConfig(ctx, config)
}

// Creates built-in system roles if missing
func (s *Store) SeedSystemRoles() error {
	ctx := context.Background()
	roles := []*v1.Role{
		{Id: "role-admin", Name: "admin", Description: "Full system access", IsSystem: true},
		{Id: "role-user", Name: "user", Description: "Standard user access", IsSystem: true, IsDefault: true},
		{Id: "role-anonymous", Name: "anonymous", Description: "Unauthenticated user access", IsSystem: true},
		{Id: "role-module", Name: "module", Description: "Module container access", IsSystem: true},
	}
	for _, role := range roles {
		_, err := s.GetRoleByName(ctx, role.Name)
		if err == nil {
			continue
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err := s.CreateRole(ctx, role); err != nil {
			return err
		}
	}
	return nil
}

// Deletes a non-system role and its user assignments
func (s *Store) DeleteRole(ctx context.Context, id string) error {
	role, err := s.GetRole(ctx, id)
	if err != nil {
		return err
	}
	if role.IsSystem {
		return fmt.Errorf("cannot delete system role")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("role_name = ?", role.Name).Delete(&v1.UserRole{}).Error; err != nil {
			return err
		}
		return tx.Delete(&v1.Role{}, "id = ?", id).Error
	})
}

// Counts distinct users assigned to a role
func (s *Store) CountUsersWithRole(ctx context.Context, roleName string) (int64, error) {
	var count int64
	err := s.db.WithContext(ctx).Model(&v1.UserRole{}).
		Where("role_name = ?", roleName).
		Distinct("user_id").
		Count(&count).Error
	return count, err
}

// Atomically increments invite usage if below max uses
func (s *Store) ClaimInviteUse(ctx context.Context, id string) (bool, error) {
	res := s.db.WithContext(ctx).Exec(
		"UPDATE registration_invites SET use_count = use_count + 1 WHERE id = ? AND (max_uses <= 0 OR use_count < max_uses)", id)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// Decrements invite usage after a failed registration
func (s *Store) ReleaseInviteUse(ctx context.Context, id string) error {
	return s.db.WithContext(ctx).Exec(
		"UPDATE registration_invites SET use_count = use_count - 1 WHERE id = ? AND use_count > 0", id).Error
}

// Renames role and updates its user assignments atomically
func (s *Store) RenameRole(ctx context.Context, role *v1.Role, oldName string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&v1.UserRole{}).Where("role_name = ?", oldName).Update("role_name", role.Name).Error; err != nil {
			return err
		}
		return tx.Save(role).Error
	})
}

// Assigns a role to a user idempotently
func (s *Store) AssignRole(ctx context.Context, userID, roleName string, source v1.RoleSource) error {
	existing, err := s.GetUserRoleAssignment(ctx, userID, roleName)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}
	return s.CreateUserRole(ctx, &v1.UserRole{
		UserId:   userID,
		RoleName: roleName,
		Source:   source,
	})
}

// Returns user role names with system roles first
func (s *Store) GetUserRoleNames(ctx context.Context, userID string) ([]string, error) {
	var names []string
	err := s.db.WithContext(ctx).
		Model(&v1.UserRole{}).
		Select("user_roles.role_name").
		Joins("LEFT JOIN roles ON roles.name = user_roles.role_name").
		Where("user_roles.user_id = ?", userID).
		Order("roles.is_system DESC, roles.name ASC").
		Pluck("user_roles.role_name", &names).Error
	if err != nil {
		return nil, err
	}
	return names, nil
}

// Deletes all auth records and clears module owner references
func (s *Store) ResetAllUsers(ctx context.Context) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("1 = 1").Delete(&v1.Session{}).Error; err != nil {
			return fmt.Errorf("failed to delete sessions: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&v1.ApiToken{}).Error; err != nil {
			return fmt.Errorf("failed to delete api tokens: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&v1.UserRole{}).Error; err != nil {
			return fmt.Errorf("failed to delete user roles: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&v1.RegistrationInvite{}).Error; err != nil {
			return fmt.Errorf("failed to delete registration invites: %w", err)
		}
		if err := tx.Where("1 = 1").Delete(&v1.User{}).Error; err != nil {
			return fmt.Errorf("failed to delete users: %w", err)
		}

		// Clear references to deleted users and tokens
		if err := tx.Model(&v1.Module{}).Where("1 = 1").Updates(map[string]any{"created_by": "", "token_id": ""}).Error; err != nil {
			return fmt.Errorf("failed to clear module references: %w", err)
		}
		return nil
	})
}

// Deletes task executions older than the cutoff
func (s *Store) PruneTaskExecutions(ctx context.Context, olderThan time.Time) error {
	return s.db.WithContext(ctx).
		Where("datetime(started_at) < datetime(?)", olderThan.UTC()).
		Delete(&v1.TaskExecution{}).Error
}

// Returns TCP or UDP transport for a module protocol
func TransportOf(p v1.ModuleProtocol) v1.NetworkTransport {
	if p == v1.ModuleProtocol_MODULE_PROTOCOL_UDP {
		return v1.NetworkTransport_NETWORK_TRANSPORT_UDP
	}
	return v1.NetworkTransport_NETWORK_TRANSPORT_TCP
}

// Lists enabled tasks subscribed to a server event
func (s *Store) ListEventTriggeredTasks(ctx context.Context, serverID string, eventType v1.TriggeredEventType) ([]*v1.ScheduledTask, error) {
	tasks, err := s.ListEventScheduledTasks(ctx, serverID, v1.TaskStatus_TASK_STATUS_ENABLED, v1.ScheduleType_SCHEDULE_TYPE_EVENT)
	if err != nil {
		return nil, err
	}
	matching := make([]*v1.ScheduledTask, 0, len(tasks))
	for _, t := range tasks {
		for _, e := range t.EventTriggers {
			if e == eventType {
				matching = append(matching, t)
				break
			}
		}
	}
	return matching, nil
}

// Max action history rows retained per server
const maxServerActions = 2000

// Appends an action entry and periodically prunes old rows
func (s *Store) AppendServerAction(ctx context.Context, action *v1.ServerAction) error {
	if action.Timestamp == nil {
		action.Timestamp = timestamppb.Now()
	}
	if err := s.CreateServerAction(ctx, action); err != nil {
		return err
	}
	if action.Id%128 == 0 {
		s.pruneServerActions(ctx, action.ServerId)
	}
	return nil
}

func (s *Store) pruneServerActions(ctx context.Context, serverID string) {
	s.db.WithContext(ctx).Exec(
		"DELETE FROM server_actions WHERE server_id = ? AND id NOT IN (SELECT id FROM server_actions WHERE server_id = ? ORDER BY id DESC LIMIT ?)",
		serverID, serverID, maxServerActions)
}

// Lists server actions oldest first after optional ID cursor
func (s *Store) GetServerActions(ctx context.Context, serverID string, afterID uint) ([]*v1.ServerAction, error) {
	var actions []*v1.ServerAction
	q := s.db.WithContext(ctx).Where("server_id = ?", serverID)
	if afterID > 0 {
		q = q.Where("id > ?", afterID)
	}
	err := q.Order("id asc").Limit(maxServerActions).Find(&actions).Error
	return actions, err
}

// Upserts mod record and persists its enabled state
func (s *Store) SaveModChoice(ctx context.Context, mod *v1.Mod) error {
	now := time.Now()
	uploaded := now
	if mod.UploadedAt != nil {
		uploaded = mod.UploadedAt.AsTime()
	}
	return s.db.WithContext(ctx).Exec(
		"INSERT INTO mods (id, server_id, file_name, name, version, mod_id, file_size, uploaded_at, updated_at, enabled) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) "+
			"ON CONFLICT(id) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at",
		mod.Id, mod.ServerId, mod.FileName, mod.DisplayName, mod.Version, mod.ModId, mod.FileSize, uploaded, now, mod.Enabled).Error
}
