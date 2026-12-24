package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/provisioner"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/indexers"
	_ "github.com/discohaus/discopanel/pkg/indexers/all"
	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/minecraft"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/proto/discopanel/v1/discopanelv1connect"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/discohaus/discopanel/pkg/transfer"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Resolves the platform mod loader for an indexed modpack
func modpackPlatformLoader(ctx context.Context, store *storage.Store, modpack *v1.IndexedModpack) (v1.ModLoader, bool) {
	if modpack.Indexer == indexers.ManualIndexer {
		// Detect CurseForge vs Modrinth format for uploaded archives
		source := optionsv1.PackSource_PACK_SOURCE_CURSEFORGE
		if packFiles, err := store.GetIndexedModpackFiles(ctx, modpack.Id); err == nil && len(packFiles) > 0 {
			if insp, err := provisioner.InspectPackArchive(packFiles[0].DownloadUrl); err == nil && insp.Format == provisioner.PackFormatModrinth {
				source = optionsv1.PackSource_PACK_SOURCE_MODRINTH
			}
		}
		return minecraft.LoaderForPackSource(source)
	}
	return minecraft.LoaderForPackSource(indexers.PackSourceFor(modpack.Indexer))
}

var _ discopanelv1connect.ModpackServiceHandler = (*ModpackService)(nil)

// Manages indexed and manually uploaded modpacks
type ModpackService struct {
	store         *storage.Store
	config        *config.Config
	log           *logger.Logger
	uploadManager *transfer.UploadManager
}

// Creates a new modpack service
func NewModpackService(store *storage.Store, cfg *config.Config, uploadManager *transfer.UploadManager, log *logger.Logger) *ModpackService {
	return &ModpackService{
		store:         store,
		config:        cfg,
		log:           log,
		uploadManager: uploadManager,
	}
}

// Instantiates a modpack indexer with its configured credential
func (s *ModpackService) getIndexer(ctx context.Context, name string) (indexers.ModpackIndexer, error) {
	apiKey := ""
	if info, ok := indexers.LookupIndexer(name); ok && info.CredentialProperty != "" {
		key, err := s.store.IndexerCredential(ctx, info.CredentialProperty)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get global settings"))
		}
		apiKey = key
		if apiKey == "" && indexers.CredentialRequired(info) {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("indexer %q requires the %s setting while the index is off", name, info.CredentialProperty))
		}
	}
	idx, err := indexers.NewIndexer(name, apiKey, s.config.Server.UserAgent)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return idx, nil
}

// Maps IndexerError kinds to connect error codes
func mapIndexerError(err error, msg string) *connect.Error {
	var ie *indexers.IndexerError
	if errors.As(err, &ie) {
		switch ie.Kind {
		case indexers.ErrRateLimit:
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("%s: %w", msg, err))
		case indexers.ErrAuth:
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s: %w", msg, err))
		case indexers.ErrNotFound:
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("%s: %w", msg, err))
		case indexers.ErrNetwork:
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: %w", msg, err))
		}
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("%s: %w", msg, err))
}

// Searches indexed modpacks with pagination and filters
func (s *ModpackService) SearchModpacks(ctx context.Context, req *connect.Request[v1.SearchModpacksRequest]) (*connect.Response[v1.SearchModpacksResponse], error) {
	msg := req.Msg

	page := int(msg.Page)
	if page < 1 {
		page = 1
	}
	pageSize := int(msg.PageSize)
	if pageSize <= 0 {
		pageSize = 20
	}
	offset := (page - 1) * pageSize

	modpacks, total, err := s.store.SearchIndexedModpacks(ctx, msg.Query, msg.GameVersion, msg.ModLoader, msg.Indexer, offset, pageSize)
	if err != nil {
		s.log.Error("Failed to search modpacks: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to search modpacks: %w", err))
	}

	favorites, _ := s.store.FavoriteModpackIDs(ctx)
	for _, modpack := range modpacks {
		modpack.IsFavorited = favorites[modpack.Id]
	}

	return connect.NewResponse(&v1.SearchModpacksResponse{
		Modpacks: modpacks,
		Total:    int32(total),
		Page:     int32(page),
		PageSize: int32(pageSize),
	}), nil
}

// Gets a specific modpack
func (s *ModpackService) GetModpack(ctx context.Context, req *connect.Request[v1.GetModpackRequest]) (*connect.Response[v1.GetModpackResponse], error) {
	modpack, err := s.store.GetIndexedModpack(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	modpack.IsFavorited, _ = s.store.IsModpackFavorited(ctx, req.Msg.Id)

	return connect.NewResponse(&v1.GetModpackResponse{
		Modpack: modpack,
	}), nil
}

// Gets a modpack by its website URL
func (s *ModpackService) GetModpackByURL(ctx context.Context, req *connect.Request[v1.GetModpackByURLRequest]) (*connect.Response[v1.GetModpackByURLResponse], error) {
	modpack, err := s.store.GetModpackByWebsiteURL(ctx, req.Msg.Url)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to lookup modpack"))
	}

	if modpack == nil {
		return connect.NewResponse(&v1.GetModpackByURLResponse{}), nil
	}

	return connect.NewResponse(&v1.GetModpackByURLResponse{
		Modpack: modpack,
	}), nil
}

// Gets modpack configuration
func (s *ModpackService) GetModpackConfig(ctx context.Context, req *connect.Request[v1.GetModpackConfigRequest]) (*connect.Response[v1.GetModpackConfigResponse], error) {
	modpack, err := s.store.GetIndexedModpack(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	modLoader := ""
	if loader, ok := modpackPlatformLoader(ctx, s.store, modpack); ok {
		modLoader = protometa.Name(loader)
	}

	config := map[string]string{
		"name":         modpack.Name,
		"description":  modpack.Summary,
		"mod_loader":   modLoader,
		"mc_version":   modpack.McVersion,
		"memory":       strconv.Itoa(int(modpack.RecommendedRam)),
		"docker_image": modpack.DockerImage,
		"modpack_file": modpack.LatestFileId, // File ID for manual modpacks
	}

	return connect.NewResponse(&v1.GetModpackConfigResponse{
		Config: config,
	}), nil
}

// Lists available versions for a modpack
func (s *ModpackService) GetModpackVersions(ctx context.Context, req *connect.Request[v1.GetModpackVersionsRequest]) (*connect.Response[v1.GetModpackVersionsResponse], error) {
	modpack, err := s.store.GetIndexedModpack(ctx, req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	// Manual modpacks have no remote versions
	if modpack.Indexer == indexers.ManualIndexer {
		return connect.NewResponse(&v1.GetModpackVersionsResponse{
			Versions: []*v1.Version{},
		}), nil
	}

	indexerClient, err := s.getIndexer(ctx, modpack.Indexer)
	if err != nil {
		return nil, err
	}

	files, err := indexerClient.GetModpackFiles(ctx, modpack.IndexerId, req.Msg.GameVersion, req.Msg.ModLoader)
	if err != nil {
		s.log.Error("Failed to get modpack files from %s: %v", modpack.Indexer, err)
		return nil, mapIndexerError(err, "failed to get modpack versions")
	}

	// Indexer returns files ordered newest first
	versions := make([]*v1.Version, 0, len(files))
	for i, file := range files {
		versions = append(versions, &v1.Version{
			Id:          file.Id,
			DisplayName: file.DisplayName,
			ReleaseType: file.ReleaseType,
			FileDate:    file.FileDate,
			SortIndex:   int32(i),
		})
	}

	return connect.NewResponse(&v1.GetModpackVersionsResponse{
		Versions: versions,
	}), nil
}

// Syncs modpacks
func (s *ModpackService) SyncModpacks(ctx context.Context, req *connect.Request[v1.SyncModpacksRequest]) (*connect.Response[v1.SyncModpacksResponse], error) {
	msg := req.Msg

	indexer := msg.Indexer
	var indexerClient indexers.ModpackIndexer
	if indexer != "" {
		var err error
		indexerClient, err = s.getIndexer(ctx, indexer)
		if err != nil {
			return nil, err
		}
	} else {
		// Fall back to first available registered indexer
		var lastErr error
		for _, info := range indexers.Indexers() {
			client, err := s.getIndexer(ctx, info.Name)
			if err != nil {
				lastErr = err
				continue
			}
			indexer, indexerClient = info.Name, client
			break
		}
		if indexerClient == nil {
			if lastErr == nil {
				lastErr = connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("no modpack indexers registered"))
			}
			return nil, lastErr
		}
	}

	searchResp, err := indexerClient.SearchModpacks(ctx, msg.Query, msg.GameVersion, msg.ModLoader, 0, 50)
	if err != nil {
		s.log.Error("Failed to search %s: %v", indexer, err)
		return nil, mapIndexerError(err, fmt.Sprintf("failed to search %s", indexer))
	}

	synced := 0
	for _, modpack := range searchResp.Modpacks {
		mcVersion := minecraft.FindMostRecentMinecraftVersion(modpack.GameVersions)

		modpack.McVersion = mcVersion
		modpack.JavaVersion = 0
		modpack.DockerImage = ""
		modpack.RecommendedRam = 6144
		if mcVersion != "" {
			major, err := docker.RequiredJavaMajor(mcVersion)
			switch {
			case err == nil:
				modpack.JavaVersion = int32(major)
				modpack.DockerImage = docker.RuntimeImageTag(major)
			case errors.Is(err, minecraft.ErrVersionUnknown):
				// Leave Java unset for unrecognized Minecraft versions
			default:
				return nil, connect.NewError(connect.CodeUnavailable, err)
			}
		}

		if err := s.store.UpsertIndexedModpack(ctx, modpack); err != nil {
			s.log.Error("Failed to store modpack %s: %v", modpack.Id, err)
			continue
		}
		synced++
	}

	return connect.NewResponse(&v1.SyncModpacksResponse{
		SyncedCount: int32(synced),
		Message:     fmt.Sprintf("Synced %d of %d modpacks", synced, searchResp.Total),
	}), nil
}

// Imports a modpack from a completed chunked upload session
func (s *ModpackService) ImportUploadedModpack(ctx context.Context, req *connect.Request[v1.ImportUploadedModpackRequest]) (*connect.Response[v1.ImportUploadedModpackResponse], error) {
	msg := req.Msg

	s.log.Info("Starting modpack upload import with sessionId: %s", msg.UploadSessionId)

	if msg.UploadSessionId == "" {
		s.log.Error("Error during modpack upload import: upload_session_id is empty")
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("upload_session_id is required"))
	}

	tempPath, originalFilename, err := s.uploadManager.GetTempPath(msg.UploadSessionId)
	if err != nil {
		s.log.Error("Failed to get upload session %s: %v", msg.UploadSessionId, err)
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("upload session not found or not completed"))
	}

	var modpackID string

	cleanupOnError := func() {
		if tempPath != "" { // Clean up temp file if session already expired
			if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
				s.log.Error("Failed to remove temp file %s: %v", tempPath, err)
			}
		}
		s.uploadManager.Cancel(msg.UploadSessionId)
		if modpackID != "" {
			if err := s.store.DeleteIndexedModpack(ctx, modpackID); err != nil {
				s.log.Error("Failed to cleanup modpack %s from database: %v", modpackID, err)
			}
		}
	}

	ext := strings.ToLower(filepath.Ext(originalFilename))
	if ext != ".zip" && ext != ".mrpack" {
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("modpack must be a .zip or .mrpack archive"))
	}

	// Inspect archive contents to detect modpack format and metadata
	inspection, err := provisioner.InspectPackArchive(tempPath)
	if err != nil {
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid modpack archive: %w", err))
	}

	modpackID = uuid.New().String()

	// Prefer caller-provided name and description over archive metadata
	name := strings.TrimSpace(msg.Name)
	if name == "" {
		name = inspection.Name
	}
	if name == "" {
		name = strings.TrimSuffix(originalFilename, filepath.Ext(originalFilename))
	}
	description := strings.TrimSpace(msg.Description)
	if description == "" {
		description = inspection.Summary
	}

	loaderName := inspection.LoaderID
	if inspection.Loader != v1.ModLoader_MOD_LOADER_UNSPECIFIED {
		loaderName = protometa.Name(inspection.Loader)
	}
	var modLoaders []string
	if loaderName != "" {
		modLoaders = []string{loaderName}
	}
	var gameVersions []string
	if inspection.McVersion != "" {
		gameVersions = []string{inspection.McVersion}
	}

	summary := fmt.Sprintf("Uploaded %s archive", inspection.Format)
	switch {
	case inspection.Version != "" && inspection.Author != "":
		summary = fmt.Sprintf("Version %s by %s", inspection.Version, inspection.Author)
	case inspection.Version != "":
		summary = fmt.Sprintf("Version %s", inspection.Version)
	}

	javaVersion := 0
	dockerImage := ""
	if inspection.McVersion != "" {
		major, err := docker.RequiredJavaMajor(inspection.McVersion)
		switch {
		case err == nil:
			javaVersion = major
			dockerImage = docker.RuntimeImageTag(major)
		case errors.Is(err, minecraft.ErrVersionUnknown):
			// Leave Java unset for unrecognized Minecraft versions
		default:
			cleanupOnError()
			return nil, connect.NewError(connect.CodeUnavailable, err)
		}
	}

	dbModpack := &v1.IndexedModpack{
		Id:             modpackID,
		IndexerId:      modpackID,
		Indexer:        indexers.ManualIndexer,
		Name:           name,
		Slug:           strings.ToLower(strings.ReplaceAll(name, " ", "-")),
		Summary:        summary,
		Description:    description,
		LogoUrl:        "",
		WebsiteUrl:     "",
		DownloadCount:  0,
		GameVersions:   gameVersions,
		ModLoaders:     modLoaders,
		LatestFileId:   modpackID,
		DateCreated:    timestamppb.Now(),
		DateModified:   timestamppb.Now(),
		DateReleased:   timestamppb.Now(),
		McVersion:      inspection.McVersion,
		JavaVersion:    int32(javaVersion),
		DockerImage:    dockerImage,
		RecommendedRam: 6144,
	}

	if err := s.store.UpsertIndexedModpack(ctx, dbModpack); err != nil {
		s.log.Error("Failed to store modpack: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to store modpack"))
	}

	manualDir := filepath.Join(s.config.Storage.DataDir, "modpacks", "manual")
	if err := os.MkdirAll(manualDir, 0755); err != nil {
		s.log.Error("Failed to create manual modpacks directory: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to store modpack file"))
	}

	fileInfo, err := os.Stat(tempPath)
	if err != nil {
		s.log.Error("Failed to stat temp file: %v", err)
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to process upload"))
	}
	fileSize := fileInfo.Size()

	destPath := filepath.Join(manualDir, modpackID+ext)
	if err := os.Rename(tempPath, destPath); err != nil {
		// Fall back to copy across filesystems
		if err := files.CopyFile(tempPath, destPath); err != nil {
			s.log.Error("Failed to move modpack file: %v", err)
			cleanupOnError()
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to store modpack file"))
		}
		os.Remove(tempPath)
	}

	s.uploadManager.CleanupSession(msg.UploadSessionId)

	dbFile := &v1.IndexedModpackFile{
		Id:               modpackID,
		ModpackId:        modpackID,
		DisplayName:      originalFilename,
		FileName:         originalFilename,
		FileDate:         timestamppb.Now(),
		FileLength:       fileSize,
		ReleaseType:      v1.ReleaseType_RELEASE_TYPE_RELEASE,
		DownloadUrl:      destPath,
		GameVersions:     gameVersions,
		ModLoader:        loaderName,
		ServerPackFileId: nil,
	}

	// Roll back import if saving the file record fails
	if err := s.store.UpsertIndexedModpackFile(ctx, dbFile); err != nil {
		s.log.Error("Failed to store modpack file entry: %v", err)
		if rerr := os.Remove(destPath); rerr != nil && !os.IsNotExist(rerr) {
			s.log.Error("Failed to remove stored modpack file %s: %v", destPath, rerr)
		}
		cleanupOnError()
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to store modpack file entry"))
	}

	s.log.Info("Successfully imported uploaded %s modpack '%s' (id: %s) from session %s", inspection.Format, name, modpackID, msg.UploadSessionId)

	return connect.NewResponse(&v1.ImportUploadedModpackResponse{
		Modpack: dbModpack,
		Message: fmt.Sprintf("Modpack '%s' uploaded successfully (%s)", name, summary),
	}), nil
}

// Deletes a manually uploaded modpack and its archive
func (s *ModpackService) DeleteModpack(ctx context.Context, req *connect.Request[v1.DeleteModpackRequest]) (*connect.Response[v1.DeleteModpackResponse], error) {
	modpackID := req.Msg.Id

	modpack, err := s.store.GetIndexedModpack(ctx, modpackID)
	if err != nil {
		s.log.Error("Failed to get modpack: %v", err)
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	if modpack.Indexer != indexers.ManualIndexer {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("only custom uploaded modpacks can be deleted"))
	}

	serversInUse, err := s.store.CheckModpackInUse(ctx, modpackID)
	if err != nil {
		s.log.Error("Failed to check modpack usage: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check modpack usage"))
	}

	if len(serversInUse) > 0 {
		serverNames := make([]string, len(serversInUse))
		for i, srv := range serversInUse {
			serverNames[i] = srv.Name
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("cannot delete modpack: currently in use by servers: %s", strings.Join(serverNames, ", ")))
	}

	files, err := s.store.GetIndexedModpackFiles(ctx, modpackID)
	if err != nil {
		s.log.Error("Failed to get modpack files: %v", err)
	}

	if len(files) > 0 && files[0].DownloadUrl != "" {
		filePath := files[0].DownloadUrl
		// Only delete archives stored inside panel modpack storage
		if !s.insideModpackStorage(filePath) {
			s.log.Debug("Not deleting modpack file outside panel storage: %s", filePath)
		} else if err := os.Remove(filePath); err != nil {
			s.log.Error("Failed to delete modpack file %s: %v", filePath, err)
			// Proceed with database delete even if file removal fails
		} else {
			s.log.Info("Deleted modpack file: %s", filePath)
		}
	}

	if err := s.store.DeleteIndexedModpack(ctx, modpackID); err != nil {
		s.log.Error("Failed to delete modpack from database: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete modpack"))
	}

	s.log.Info("Successfully deleted modpack %s (%s)", modpack.Name, modpackID)
	return connect.NewResponse(&v1.DeleteModpackResponse{
		Message: fmt.Sprintf("Modpack '%s' deleted successfully", modpack.Name),
	}), nil
}

// Toggles modpack favorite status
func (s *ModpackService) ToggleFavorite(ctx context.Context, req *connect.Request[v1.ToggleFavoriteRequest]) (*connect.Response[v1.ToggleFavoriteResponse], error) {
	modpackID := req.Msg.Id

	isFavorited, err := s.store.IsModpackFavorited(ctx, modpackID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to check favorite status"))
	}

	if isFavorited {
		if err := s.store.RemoveModpackFavorite(ctx, modpackID); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to remove favorite"))
		}
	} else {
		if err := s.store.CreateModpackFavorite(ctx, &v1.ModpackFavorite{ModpackId: modpackID}); err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to add favorite"))
		}
	}

	return connect.NewResponse(&v1.ToggleFavoriteResponse{
		IsFavorited: !isFavorited,
		Message:     fmt.Sprintf("Modpack %s", map[bool]string{true: "unfavorited", false: "favorited"}[isFavorited]),
	}), nil
}

// Lists favorite modpacks
func (s *ModpackService) ListFavorites(ctx context.Context, req *connect.Request[v1.ListFavoritesRequest]) (*connect.Response[v1.ListFavoritesResponse], error) {
	favorites, err := s.store.ListFavoriteModpacks(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to list favorites"))
	}

	// Skip orphaned favorites missing a modpack record
	modpacks := make([]*v1.IndexedModpack, 0, len(favorites))
	for _, fav := range favorites {
		if fav.Modpack == nil {
			continue
		}
		fav.Modpack.IsFavorited = true
		modpacks = append(modpacks, fav.Modpack)
	}

	return connect.NewResponse(&v1.ListFavoritesResponse{
		Modpacks: modpacks,
	}), nil
}

// Returns indexer availability and indexed modpack counts
func (s *ModpackService) GetIndexerStatus(ctx context.Context, req *connect.Request[v1.GetIndexerStatusRequest]) (*connect.Response[v1.GetIndexerStatusResponse], error) {
	globalSettings, _, err := s.store.GetGlobalSettings(ctx)
	if err != nil {
		s.log.Error("Failed to get global settings: %v", err)
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get global settings"))
	}

	modpacksByIndexer := make(map[string]int32)
	totalModpacks := int32(0)
	if counts, err := s.store.CountIndexedModpacksByIndexer(ctx); err == nil {
		for indexer, count := range counts {
			modpacksByIndexer[indexer] = int32(count)
			totalModpacks += int32(count)
		}
	}

	// Check indexer credentials unless using the central index
	indexersAvailable := map[string]bool{
		indexers.ManualIndexer: true,
	}
	for _, info := range indexers.Indexers() {
		available := true
		if indexers.CredentialRequired(info) {
			available = propertyValueByKey(globalSettings, info.CredentialProperty) != ""
		}
		indexersAvailable[info.Name] = available
	}

	return connect.NewResponse(&v1.GetIndexerStatusResponse{
		IndexersAvailable: indexersAvailable,
		TotalModpacks:     totalModpacks,
		ModpacksByIndexer: modpacksByIndexer,
	}), nil
}

// Syncs available file versions for an indexed modpack
func (s *ModpackService) SyncModpackFiles(ctx context.Context, req *connect.Request[v1.SyncModpackFilesRequest]) (*connect.Response[v1.SyncModpackFilesResponse], error) {
	modpackID := req.Msg.Id

	modpack, err := s.store.GetIndexedModpack(ctx, modpackID)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("modpack not found"))
	}

	indexerClient, err := s.getIndexer(ctx, modpack.Indexer)
	if err != nil {
		return nil, err
	}

	files, err := indexerClient.GetModpackFiles(ctx, modpack.IndexerId, "", "")
	if err != nil {
		s.log.Error("Failed to get modpack files: %v", err)
		return nil, mapIndexerError(err, "failed to get modpack files")
	}

	synced := 0
	for _, file := range files {
		if err := s.store.UpsertIndexedModpackFile(ctx, file); err != nil {
			s.log.Error("Failed to store modpack file %s: %v", file.Id, err)
			continue
		}
		synced++
	}

	return connect.NewResponse(&v1.SyncModpackFilesResponse{
		SyncedCount: int32(synced),
		Message:     fmt.Sprintf("Synced %d of %d files", synced, len(files)),
	}), nil
}

// Reports whether path is a local file inside {DataDir}/modpacks
func (s *ModpackService) insideModpackStorage(path string) bool {
	if s.config == nil || strings.Contains(path, "://") {
		return false
	}
	root, err := filepath.Abs(filepath.Join(s.config.Storage.DataDir, "modpacks"))
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil || abs == root {
		return false
	}
	return files.Within(root, abs)
}
