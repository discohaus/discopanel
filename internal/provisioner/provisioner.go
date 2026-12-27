// Provisions server files and config before containers start
package provisioner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	storage "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/internal/docker"
	"github.com/discohaus/discopanel/internal/metrics"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/files"
	"github.com/discohaus/discopanel/pkg/javaversions"
	"github.com/discohaus/discopanel/pkg/logger"
	"github.com/discohaus/discopanel/pkg/minecraft"
	optionsv1 "github.com/discohaus/discopanel/pkg/proto/discopanel/options/v1"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/discohaus/discopanel/pkg/runtimespec"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Callback receiving provisioning status lines for a server
type ProgressSink func(serverID string, message string)

type Provisioner struct {
	store  *storage.Store
	docker *docker.Client
	cfg    *config.Config
	log    *logger.Logger
	rec    *metrics.Recorder
	sink   ProgressSink

	mu     sync.Mutex
	active map[string]*sync.Mutex // Per-server provisioning locks
}

// Resolved versions and files from a provisioning run
type Result struct {
	Loader        v1.ModLoader
	LoaderVersion string
	McVersion     string
	JavaMajor     int
	Modpack       *v1.ModpackRef // Installed modpack metadata when applicable
	PackFiles     []string       // Relative file paths installed by the modpack
}

func New(store *storage.Store, dockerClient *docker.Client, cfg *config.Config, rec *metrics.Recorder, log *logger.Logger) *Provisioner {
	return &Provisioner{
		store:  store,
		docker: dockerClient,
		cfg:    cfg,
		log:    log,
		rec:    rec,
		active: make(map[string]*sync.Mutex),
	}
}

// Registers callback for provisioning progress messages
func (p *Provisioner) SetProgressSink(sink ProgressSink) {
	p.sink = sink
}

func (p *Provisioner) progress(server *v1.Server, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	p.log.Info("provisioner [%s]: %s", server.Name, msg)
	if p.sink != nil {
		p.sink(server.Id, msg)
	}
}

// Logs progress and records an activity ledger entry
func (p *Provisioner) action(ctx context.Context, server *v1.Server, source string, kind v1.ServerActionKind, attrs metrics.Attrs, format string, args ...any) {
	p.progress(server, format, args...)
	if p.rec != nil {
		p.rec.Record(metrics.WithSource(ctx, source), server.Id, kind, attrs, format, args...)
	}
}

func (p *Provisioner) serverLock(serverID string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l, ok := p.active[serverID]; ok {
		return l
	}
	l := &sync.Mutex{}
	p.active[serverID] = l
	return l
}

// Target modpack source, ID, and optional version
type desiredModpack struct {
	source    optionsv1.PackSource
	id        string
	versionID string // Empty uses installed or latest version
}

// Idempotently provisions server files and applies config
func (p *Provisioner) Ensure(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties) (*Result, error) {
	lock := p.serverLock(server.Id)
	lock.Lock()
	defer lock.Unlock()

	if err := os.MkdirAll(server.DataPath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create server data directory: %w", err)
	}

	// Require EULA acceptance before downloading server files
	if !strings.EqualFold(strVal(cfg.Eula), "true") {
		return nil, fmt.Errorf("the Minecraft EULA must be accepted before the server can start")
	}

	force := cfg.ForceProvision != nil && *cfg.ForceProvision
	manifest, err := runtimespec.ReadManifest(server.DataPath)
	if err != nil {
		p.progress(server, "provision manifest unreadable (%v), re-provisioning", err)
		manifest = nil
	}

	desired := p.desiredModpackFor(server, cfg)
	p.settleModrinthPin(ctx, cfg, desired, manifest)

	var result *Result
	if p.needsInstall(server, manifest, desired, force, pinnedLoaderVersion(server, cfg)) {
		if err := p.snapshotWorld(server); err != nil {
			// Fail first install if pre-provision world backup fails
			if manifest == nil {
				return nil, fmt.Errorf("world snapshot before the first install failed, resolve this and start again: %w", err)
			}
			p.log.Warn("Pre-provision snapshot failed: %v", err)
		}
		result, err = p.install(ctx, server, cfg, desired, force)
		if err != nil {
			return nil, err
		}

		mref := (*v1.ModpackRef)(nil)
		if desired != nil {
			mref = &v1.ModpackRef{
				Source:    desired.source,
				Id:        desired.id,
				VersionId: desired.versionID,
			}
			// Remove stale files and superseded mods from previous pack
			if manifest != nil {
				p.sweepStalePackFiles(ctx, server, manifest.PackFiles, result.PackFiles)
			}
			p.sweepSupersededMods(ctx, server, result.PackFiles)
		}
		result.Modpack = mref
		if err := runtimespec.WriteManifest(server.DataPath, &v1.Manifest{
			Version:       1,
			Loader:        server.ModLoader,
			LoaderVersion: result.LoaderVersion,
			McVersion:     result.McVersion,
			JavaMajor:     int32(result.JavaMajor),
			Modpack:       mref,
			PackFiles:     result.PackFiles,
			ProvisionedAt: timestamppb.Now(),
		}); err != nil {
			return nil, fmt.Errorf("failed to write provision manifest: %w", err)
		}
		p.action(ctx, server, "provisioner", v1.ServerActionKind_SERVER_ACTION_KIND_PROVISION_INSTALL,
			metrics.Attrs{"loader": protometa.Name(result.Loader), "loader_version": result.LoaderVersion, "mc_version": result.McVersion},
			"installed server files (%s %s, MC %s, Java %d)",
			protometa.Name(result.Loader), result.LoaderVersion, result.McVersion, result.JavaMajor)
	} else {
		result = &Result{
			Loader:        manifest.Loader,
			LoaderVersion: manifest.LoaderVersion,
			McVersion:     manifest.McVersion,
			JavaMajor:     int(manifest.JavaMajor),
			Modpack:       manifest.Modpack,
			PackFiles:     manifest.PackFiles,
		}
		p.progress(server, "server files verified (%s %s, MC %s, Java %d)",
			protometa.Name(result.Loader), result.LoaderVersion, result.McVersion, result.JavaMajor)
	}

	// Disable client-only mods on every modpack provision pass
	if desired != nil {
		p.disableClientOnlyMods(ctx, server, storage.ForceIncludePatterns(cfg), nil)
	}

	// Always regenerate panel-managed config files
	if err := p.applyConfigFiles(ctx, server, cfg, result.McVersion, force); err != nil {
		return nil, fmt.Errorf("failed to apply configuration files: %w", err)
	}

	return result, nil
}

// Returns pinned loader version when supported
func pinnedLoaderVersion(server *v1.Server, cfg *v1.ServerProperties) string {
	switch server.ModLoader {
	case v1.ModLoader_MOD_LOADER_FORGE, v1.ModLoader_MOD_LOADER_NEOFORGE:
		return strVal(cfg.ForgeVersion)
	}
	return ""
}

func (p *Provisioner) needsInstall(server *v1.Server, manifest *v1.Manifest, desired *desiredModpack, force bool, pinned string) bool {
	if force || manifest == nil {
		return true
	}
	if manifest.Loader != server.ModLoader {
		return true
	}
	// Reinstall when pinned loader version changes
	if pinned != "" && manifest.LoaderVersion != pinned {
		return true
	}
	// Modpack servers derive MC version from the pack
	if desired == nil && manifest.McVersion != server.McVersion {
		return true
	}

	var installed *v1.ModpackRef = manifest.Modpack
	switch {
	case desired == nil && installed != nil,
		desired != nil && installed == nil:
		return true
	case desired != nil && installed != nil:
		if desired.source != installed.Source || desired.id != installed.Id {
			return true
		}
		if desired.versionID != "" && desired.versionID != installed.VersionId {
			return true
		}
	}

	// Reinstall if recorded launch target is missing
	spec, err := runtimespec.ReadLaunchSpec(server.DataPath)
	if err != nil {
		return true
	}
	return !launchTargetExists(server.DataPath, spec)
}

// Backs up world directories before reinstalling server files
func (p *Provisioner) snapshotWorld(server *v1.Server) error {
	if p.cfg == nil || p.cfg.Storage.BackupDir == "" {
		return nil
	}
	worldDirs, err := files.FindWorldDirs(server.DataPath)
	if err != nil || len(worldDirs) == 0 {
		return nil
	}
	rels := make([]string, 0, len(worldDirs))
	for _, w := range worldDirs {
		if rel, err := filepath.Rel(server.DataPath, w); err == nil {
			rels = append(rels, rel)
		}
	}
	destDir := filepath.Join(p.cfg.Storage.BackupDir, filepath.Base(server.DataPath))
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return err
	}
	dest := filepath.Join(destDir, fmt.Sprintf("pre-provision_%s.zip", time.Now().UTC().Format("20060102-150405")))
	if _, err := files.CreateZipArchive(rels, server.DataPath, dest, true); err != nil {
		return err
	}
	p.progress(server, "world snapshot saved (%s)", filepath.Base(dest))
	return nil
}

// Resolves desired modpack target from server settings
func (p *Provisioner) desiredModpackFor(server *v1.Server, cfg *v1.ServerProperties) *desiredModpack {
	source := minecraft.PackSourceFor(server.ModLoader)
	if source == optionsv1.PackSource_PACK_SOURCE_UNSPECIFIED {
		return nil
	}
	// Uploaded zip archives take precedence over remote pack IDs
	if v := strVal(cfg.CfModpackZip); v != "" {
		return &desiredModpack{source: optionsv1.PackSource_PACK_SOURCE_ZIP, id: v}
	}
	switch source {
	case optionsv1.PackSource_PACK_SOURCE_CURSEFORGE:
		slug, fileID := parseCurseForgeRef(strVal(cfg.CfPageUrl), strVal(cfg.CfSlug), strVal(cfg.CfFileId))
		return &desiredModpack{source: optionsv1.PackSource_PACK_SOURCE_CURSEFORGE, id: slug, versionID: fileID}
	case optionsv1.PackSource_PACK_SOURCE_MODRINTH:
		project, version := parseModrinthRef(strVal(cfg.ModrinthModpack), strVal(cfg.ModrinthVersion))
		return &desiredModpack{source: optionsv1.PackSource_PACK_SOURCE_MODRINTH, id: project, versionID: version}
	default:
		return &desiredModpack{source: source}
	}
}

type installFunc func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error)

// Native installers keyed by mod loader
var loaderInstallers = map[v1.ModLoader]installFunc{
	v1.ModLoader_MOD_LOADER_VANILLA: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installVanilla(ctx, server)
	},
	v1.ModLoader_MOD_LOADER_FABRIC: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installFabric(ctx, server, "")
	},
	v1.ModLoader_MOD_LOADER_QUILT: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installQuilt(ctx, server, cfg, "")
	},
	v1.ModLoader_MOD_LOADER_FORGE: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installForge(ctx, server, cfg, strVal(cfg.ForgeVersion))
	},
	v1.ModLoader_MOD_LOADER_NEOFORGE: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installNeoForge(ctx, server, cfg, strVal(cfg.ForgeVersion))
	},
	v1.ModLoader_MOD_LOADER_PAPER: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installPaperMC(ctx, server, "paper")
	},
	v1.ModLoader_MOD_LOADER_FOLIA: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installPaperMC(ctx, server, "folia")
	},
	v1.ModLoader_MOD_LOADER_PURPUR: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installPurpur(ctx, server)
	},
	v1.ModLoader_MOD_LOADER_AUTO_CURSEFORGE: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installPack(ctx, server, cfg, desired, force)
	},
	v1.ModLoader_MOD_LOADER_CURSEFORGE: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installPack(ctx, server, cfg, desired, force)
	},
	v1.ModLoader_MOD_LOADER_MODRINTH: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installPack(ctx, server, cfg, desired, force)
	},
	v1.ModLoader_MOD_LOADER_CUSTOM: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installCustom(ctx, server, cfg)
	},
	v1.ModLoader_MOD_LOADER_SPIGOT: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installGetBukkit(ctx, server, "spigot", v1.ModLoader_MOD_LOADER_SPIGOT)
	}),
	v1.ModLoader_MOD_LOADER_BUKKIT: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installGetBukkit(ctx, server, "craftbukkit", v1.ModLoader_MOD_LOADER_BUKKIT)
	}),
	v1.ModLoader_MOD_LOADER_PUFFERFISH: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installPufferfish(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_SPONGE_VANILLA: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installSpongeVanilla(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_SPONGE_FORGE: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installSpongeForge(ctx, server, cfg)
	}),
	v1.ModLoader_MOD_LOADER_MOHIST: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installMohistProject(ctx, server, "mohist", v1.ModLoader_MOD_LOADER_MOHIST)
	}),
	v1.ModLoader_MOD_LOADER_YOUER: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installMohistProject(ctx, server, "youer", v1.ModLoader_MOD_LOADER_YOUER)
	}),
	v1.ModLoader_MOD_LOADER_BANNER: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installMohistProject(ctx, server, "banner", v1.ModLoader_MOD_LOADER_BANNER)
	}),
	v1.ModLoader_MOD_LOADER_CATSERVER: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installCatServer(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_ARCLIGHT: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installArclight(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_MAGMA: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installMagma(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_MAGMA_MAINTAINED: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installMagmaMaintained(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_KETTING: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installKetting(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_CRUCIBLE: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installCrucible(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_LIMBO: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installLimbo(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_NANO_LIMBO: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installNanoLimbo(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_GLOWSTONE: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installGlowstone(ctx, server)
	}),
	v1.ModLoader_MOD_LOADER_FTBA: adoptable(func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		return p.installFTBA(ctx, server, cfg, force)
	}),
}

// Lets custom settings and uploaded files stand in for installers
func adoptable(fn installFunc) installFunc {
	return func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
		if strVal(cfg.CustomServer) != "" || strVal(cfg.CustomJarExec) != "" {
			p.progress(server, "using the configured custom launch settings...")
			return p.installCustom(ctx, server, cfg)
		}
		result, err := fn(p, ctx, server, cfg, desired, force)
		var missing *noBuildError
		if !errors.As(err, &missing) {
			return result, err
		}
		// Changed loader or version must not reuse old files
		if manifest, _ := runtimespec.ReadManifest(server.DataPath); manifest != nil &&
			(manifest.Loader != server.ModLoader || manifest.McVersion != server.McVersion) {
			return nil, err
		}
		// Keep servers running when upstream dropped their version
		spec := detectPackLaunch(server.DataPath, server.ModLoader)
		if spec == nil {
			return nil, err
		}
		p.progress(server, "%v, starting the server files already in the data directory", err)
		if err := p.adoptServerPackVersion(ctx, server, spec); err != nil {
			return nil, err
		}
		return p.finishLaunch(server, spec, server.ModLoader, "", server.McVersion)
	}
}

// Reports whether loader has a built-in installer
func HasNativeInstaller(loader v1.ModLoader) bool {
	_, ok := loaderInstallers[loader]
	return ok
}

// Versioned loader installers used by modpacks
var packLoaderInstallers = map[v1.ModLoader]func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, version string) (*Result, error){
	v1.ModLoader_MOD_LOADER_FABRIC: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, version string) (*Result, error) {
		return p.installFabric(ctx, server, version)
	},
	v1.ModLoader_MOD_LOADER_QUILT: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, version string) (*Result, error) {
		return p.installQuilt(ctx, server, cfg, version)
	},
	v1.ModLoader_MOD_LOADER_FORGE: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, version string) (*Result, error) {
		return p.installForge(ctx, server, cfg, version)
	},
	v1.ModLoader_MOD_LOADER_NEOFORGE: func(p *Provisioner, ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, version string) (*Result, error) {
		return p.installNeoForge(ctx, server, cfg, version)
	},
}

// Installs a pack loader preserving the server modloader field
func (p *Provisioner) installLoaderForPack(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, loader v1.ModLoader, version string) (*Result, error) {
	fn, ok := packLoaderInstallers[loader]
	if !ok {
		return nil, fmt.Errorf("packs cannot install loader %q", protometa.Name(loader))
	}
	result, err := fn(p, ctx, server, cfg, version)
	if err != nil {
		return nil, err
	}
	// Keep pack platform loader while recording resolved version
	result.Loader = server.ModLoader
	return result, nil
}

// Installs server files for the configured loader
func (p *Provisioner) install(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, desired *desiredModpack, force bool) (*Result, error) {
	p.progress(server, "provisioning %s server (MC %s)...", protometa.Name(server.ModLoader), server.McVersion)
	p.pruneCaches()

	if fn, ok := loaderInstallers[server.ModLoader]; ok {
		return fn(p, ctx, server, cfg, desired, force)
	}
	// Fall back to custom launch config for unsupported loaders
	if strVal(cfg.CustomServer) != "" || strVal(cfg.CustomJarExec) != "" {
		return p.installCustom(ctx, server, cfg)
	}
	// Detect FTB pack references left in the data directory
	if packID, versionID, ok := ftbDataDirRef(server.DataPath); ok {
		return p.installFTBRef(ctx, server, cfg, packID, versionID, force)
	}
	// Detect existing runnable server files uploaded by user
	if spec := detectPackLaunch(server.DataPath, server.ModLoader); spec != nil {
		p.progress(server, "found launchable server files for %s", protometa.Name(server.ModLoader))
		if err := p.adoptServerPackVersion(ctx, server, spec); err != nil {
			return nil, err
		}
		return p.finishLaunch(server, spec, server.ModLoader, "", server.McVersion)
	}
	return nil, fmt.Errorf(
		"mod loader %q has no native DiscoPanel installer: upload your server files to the data directory and set the Custom Server JAR or Custom JAR Execution fields",
		protometa.Name(server.ModLoader))
}

// Resolves Java version, writes launch spec, and builds Result
func (p *Provisioner) finishLaunch(server *v1.Server, spec *v1.LaunchSpec, loader v1.ModLoader, loaderVersion, mcVersion string) (*Result, error) {
	return p.finishLaunchJava(server, spec, loader, loaderVersion, mcVersion, 0)
}

// Finishes a launch on at least the given Java release
func (p *Provisioner) finishLaunchJava(server *v1.Server, spec *v1.LaunchSpec, loader v1.ModLoader, loaderVersion, mcVersion string, minJava int) (*Result, error) {
	javaMajor, err := docker.RequiredJavaMajor(mcVersion)
	if err != nil {
		return nil, err
	}
	if javaMajor < minJava {
		javaMajor = javaversions.Published(minJava)
	}
	spec.Version = 1
	spec.Loader = loader
	spec.McVersion = mcVersion
	spec.JavaMajor = int32(javaMajor)

	if !launchTargetExists(server.DataPath, spec) {
		return nil, fmt.Errorf("launch target %q missing after installation", launchTarget(spec))
	}
	if err := runtimespec.WriteLaunchSpec(server.DataPath, spec); err != nil {
		return nil, fmt.Errorf("failed to write launch spec: %w", err)
	}

	return &Result{
		Loader:        loader,
		LoaderVersion: loaderVersion,
		McVersion:     mcVersion,
		JavaMajor:     javaMajor,
	}, nil
}

func launchTarget(spec *v1.LaunchSpec) string {
	switch spec.Kind {
	case v1.LaunchKind_LAUNCH_KIND_JAR:
		return spec.Jar
	case v1.LaunchKind_LAUNCH_KIND_ARGS_FILE:
		return spec.ArgsFile
	default:
		return spec.Exec
	}
}

func launchTargetExists(dataPath string, spec *v1.LaunchSpec) bool {
	switch spec.Kind {
	case v1.LaunchKind_LAUNCH_KIND_JAR:
		return fileExists(joinData(dataPath, spec.Jar))
	case v1.LaunchKind_LAUNCH_KIND_ARGS_FILE:
		return fileExists(joinData(dataPath, spec.ArgsFile))
	case v1.LaunchKind_LAUNCH_KIND_CUSTOM:
		return spec.Exec != ""
	default:
		return false
	}
}

// Disables client-only mods while respecting user mod toggles
func (p *Provisioner) disableClientOnlyMods(ctx context.Context, server *v1.Server, forceIncludes, packFlagged []string) {
	modsDir := minecraft.GetModsPath(server.DataPath, server.ModLoader)
	if modsDir == "" {
		return
	}
	choices := p.userModChoices(ctx, server.Id)
	metas := slices.Clone(minecraft.ScanModsDir(modsDir))
	for i := range metas {
		if !metas[i].ClientOnly && minecraft.MatchesPatterns(metas[i].FileName, packFlagged) {
			metas[i].ClientOnly = true
		}
	}
	for _, meta := range minecraft.ClientOnlySweep(metas, forceIncludes) {
		if enabled, chosen := choices[meta.FileName]; chosen && enabled {
			continue
		}
		if err := minecraft.DisableModJar(modsDir, meta.FileName); err != nil {
			p.progress(server, "could not disable client-only mod %s (%v)", meta.FileName, err)
			continue
		}
		p.action(ctx, server, "mod check", v1.ServerActionKind_SERVER_ACTION_KIND_MOD_DISABLE, metrics.Attrs{"file": meta.FileName, "reason": "client-only"}, "disabled client-only mod %s", meta.FileName)
	}
	// Re-disable mods the user previously turned off
	for name, enabled := range choices {
		if enabled || !fileExists(filepath.Join(modsDir, name)) {
			continue
		}
		if err := minecraft.DisableModJar(modsDir, name); err != nil {
			p.progress(server, "could not disable mod %s (%v)", name, err)
			continue
		}
		p.action(ctx, server, "mod check", v1.ServerActionKind_SERVER_ACTION_KIND_MOD_DISABLE, metrics.Attrs{"file": name, "reason": "user choice"}, "disabled mod %s per user choice", name)
	}
}

// Loads user mod enable/disable choices keyed by filename
func (p *Provisioner) userModChoices(ctx context.Context, serverID string) map[string]bool {
	rows, err := p.store.ListServerMods(ctx, serverID)
	if err != nil {
		p.log.Error("Failed to load user mod choices: %v", err)
		return nil
	}
	choices := make(map[string]bool, len(rows))
	for _, row := range rows {
		choices[row.FileName] = row.Enabled
	}
	return choices
}

func (p *Provisioner) runInstallerContainer(ctx context.Context, server *v1.Server, cfg *v1.ServerProperties, cmd []string) error {
	javaMajor, err := docker.RequiredJavaMajor(server.McVersion)
	if err != nil {
		return err
	}
	image := p.docker.RuntimeImage(javaMajor)

	uid := 1000
	gid := 1000
	if cfg.Uid != nil {
		uid = int(*cfg.Uid)
	}
	if cfg.Gid != nil {
		gid = int(*cfg.Gid)
	}

	// Chown data dir for non-root installer container user
	if os.Getuid() == 0 && uid > 0 {
		chownTree(server.DataPath, uid, gid)
	}

	opts := docker.OneShotOptions{
		Image:      image,
		Cmd:        cmd,
		DataPath:   server.DataPath,
		WorkingDir: "/data",
		User:       fmt.Sprintf("%d:%d", uid, gid),
		Name:       fmt.Sprintf("discopanel-install-%s", server.Id),
		Labels: map[string]string{
			"discopanel.server.id": server.Id,
			"discopanel.managed":   "true",
			"discopanel.oneshot":   "true",
		},
	}

	return p.docker.RunOneShot(ctx, opts, func(line string) {
		p.progress(server, "[installer] %s", line)
	})
}

// Best-effort recursive lchown on a directory tree
func chownTree(dir string, uid, gid int) {
	_ = filepath.WalkDir(dir, func(name string, _ fs.DirEntry, err error) error {
		if err == nil {
			_ = os.Lchown(name, uid, gid)
		}
		return nil
	})
}

func strVal(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

func boolVal(b *bool) bool {
	return b != nil && *b
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
