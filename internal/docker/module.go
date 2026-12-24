package docker

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	shellparse "github.com/arkady-emelyanov/go-shellparse"
	"github.com/discohaus/discopanel/internal/alias"
	models "github.com/discohaus/discopanel/internal/db"
	"github.com/discohaus/discopanel/pkg/config"
	"github.com/discohaus/discopanel/pkg/files"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/protometa"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
	"google.golang.org/protobuf/proto"
)

// Creates a module container with optional sibling module context
func (c *Client) CreateModuleContainer(ctx context.Context, module *v1.Module, template *v1.ModuleTemplate, server *v1.Server, serverConfig *v1.ServerProperties, cfg *config.Config, siblingModules ...map[string]*v1.Module) (string, error) {
	imageName := template.DockerImage
	if imageName == "" {
		return "", fmt.Errorf("module template has no Docker image configured")
	}

	if err := c.ensureImage(ctx, imageName, nil); err != nil {
		return "", err
	}

	aliasCtx := &alias.Context{
		Server:           server,
		ServerProperties: serverConfig,
		Module:           module,
		Config:           cfg,
	}
	if len(siblingModules) > 0 && siblingModules[0] != nil {
		aliasCtx.Modules = siblingModules[0]
	}

	env := c.buildModuleEnv(module, server, aliasCtx)

	c.log.Debug("Creating container for module %s with image %s", module.Id, imageName)

	exposedPorts := nat.PortSet{}
	portBindings := nat.PortMap{}

	for _, port := range module.Ports {
		if port == nil || port.ContainerPort == 0 {
			continue
		}

		dockerProto := protometa.Name(models.TransportOf(port.Protocol))
		natPort := nat.Port(fmt.Sprintf("%d/%s", port.ContainerPort, dockerProto))
		exposedPorts[natPort] = struct{}{}

		// Skip host port binding when proxy is enabled
		if port.HostPort > 0 && !port.ProxyEnabled {
			portBindings[natPort] = []nat.PortBinding{
				{HostIP: "0.0.0.0", HostPort: fmt.Sprintf("%d", port.HostPort)},
			}
		}

		c.log.Debug("Added port for module %s: %s (%d:%d/%s, proxy=%t)",
			module.Id, port.Name, port.HostPort, port.ContainerPort, port.Protocol, port.ProxyEnabled)
	}

	// Resolve volume mounts from module configuration
	vols := c.resolveVolumes(module.VolumeOverrides, aliasCtx)
	if server != nil {
		resolveWorldSources(vols, server.DataPath)
	}
	// Validate bind paths after world rewrite
	if err := checkJailedBinds(vols, moduleJails(module, server, cfg)...); err != nil {
		return "", err
	}

	vols, err := c.mountModuleCerts(module, template, cfg, vols)
	if err != nil {
		return "", err
	}

	// Pre-create bind source directories before container creation
	for _, vol := range vols {
		if IsNamedVolume(vol) {
			continue
		}
		if !vol.CreateDir && !vol.ReadOnly {
			continue
		}
		if _, err := os.Stat(vol.Source); os.IsNotExist(err) {
			if err := os.MkdirAll(vol.Source, 0755); err != nil {
				c.log.Warn("Failed to pre-create mount directory %s: %v", vol.Source, err)
			}
		}
	}

	mounts := c.volumesToMounts(vols)

	siblings := map[string]*v1.Module{}
	if len(siblingModules) > 0 && siblingModules[0] != nil {
		siblings = siblingModules[0]
	}
	config := &container.Config{
		Image:        imageName,
		Env:          env,
		Tty:          true,
		AttachStdout: true,
		AttachStderr: true,
		ExposedPorts: exposedPorts,
		Labels: map[string]string{
			"discopanel.module.id":          module.Id,
			"discopanel.module.name":        module.Name,
			"discopanel.module.server_id":   module.ServerId,
			"discopanel.module.template_id": module.TemplateId,
			"discopanel.managed":            "true",
			LabelModuleConfigHash:           c.DesiredModuleConfigHash(module, template, server, serverConfig, cfg, siblings),
		},
	}

	for key, val := range c.config.Labels {
		if strings.HasPrefix(key, "discopanel.") {
			continue
		}
		config.Labels[key] = val
	}

	uid, gid := alias.Substitute(module.Uid, aliasCtx), alias.Substitute(module.Gid, aliasCtx)
	if uid != "" || gid != "" {
		config.User = fmt.Sprintf("%s:%s", uid, gid)
	}

	// Prefer module command override over template default
	cmd := module.CmdOverride
	if cmd == "" {
		cmd = template.DefaultCmd
	}
	if cmd != "" {
		cmdArgs, err := shellparse.StringToSlice(cmd)
		if err != nil {
			c.log.Warn("Failed to parse module command %q: %v, using as single arg", cmd, err)
			cmdArgs = []string{cmd}
		}
		config.Cmd = cmdArgs
		c.log.Debug("Setting container command for module %s: %v", module.Id, config.Cmd)
	}

	memory := int64(module.Memory)
	if memory == 0 {
		memory = 512
	}

	logDriver := module.LogDriver
	if logDriver == "" {
		logDriver = c.DefaultLogDriver()
	}

	hostConfig := &container.HostConfig{
		PortBindings: portBindings,
		Mounts:       mounts,
		RestartPolicy: container.RestartPolicy{
			Name: "unless-stopped",
		},
		Resources: container.Resources{
			Memory:     memory * 1024 * 1024,
			MemorySwap: memory * 1024 * 1024,
		},
		LogConfig:  buildLogConfig(logDriver),
		ExtraHosts: []string{"host.docker.internal:host-gateway"},
	}

	// Apply template security options for sandboxed clients
	if len(template.DefaultSecurityOpt) > 0 {
		hostConfig.SecurityOpt = template.DefaultSecurityOpt
	}

	if module.CpuLimit > 0 {
		hostConfig.Resources.NanoCPUs = int64(module.CpuLimit * 1e9)
	}

	// Attach module to the managed server network
	networkConfig := &network.NetworkingConfig{}
	if c.config.NetworkName != "" {
		networkConfig.EndpointsConfig = map[string]*network.EndpointSettings{
			c.config.NetworkName: {},
		}
	}

	resp, err := c.docker.ContainerCreate(
		ctx, config, hostConfig, networkConfig, nil,
		models.ModuleContainerName(module.Id),
	)
	if err != nil {
		return "", fmt.Errorf("failed to create module container: %w", err)
	}

	return resp.ID, nil
}

// Builds environment variables for a module container
func (c *Client) buildModuleEnv(module *v1.Module, server *v1.Server, aliasCtx *alias.Context) []string {
	env := make([]string, 0)

	// Global modules have no attached server
	if server != nil {
		env = append(env,
			fmt.Sprintf("DISCOPANEL_SERVER_ID=%s", server.Id),
			fmt.Sprintf("DISCOPANEL_SERVER_NAME=%s", server.Name),
			fmt.Sprintf("DISCOPANEL_SERVER_HOST=discopanel-server-%s", server.Id),
			fmt.Sprintf("DISCOPANEL_SERVER_PORT=%d", models.InContainerPort(server)),
		)
	}
	env = append(env,
		fmt.Sprintf("DISCOPANEL_MODULE_ID=%s", module.Id),
		fmt.Sprintf("DISCOPANEL_MODULE_NAME=%s", module.Name),
	)

	// Provide default panel URL overridable by user env
	if aliasCtx != nil && aliasCtx.Config != nil {
		env = append(env, fmt.Sprintf("DISCOPANEL_URL=%s", c.ModulePanelURL(aliasCtx.Config.Server.Port)))
	}

	if module.TokenPlaintext != "" {
		env = append(env, fmt.Sprintf("DISCOPANEL_API_TOKEN=%s", module.TokenPlaintext))
	}

	// Sort env vars to keep config hash stable
	for _, key := range slices.Sorted(maps.Keys(module.EnvOverrides)) {
		resolvedValue := alias.Substitute(module.EnvOverrides[key], aliasCtx)
		env = append(env, fmt.Sprintf("%s=%s", key, resolvedValue))
	}

	return env
}

// Redirects default world binds to actual world directory
func resolveWorldSources(vols []*v1.VolumeMount, dataPath string) {
	worldDir, err := files.FindWorldDir(dataPath)
	if err != nil || worldDir == "" {
		return
	}
	declared := filepath.Join(dataPath, "world")
	if filepath.Clean(worldDir) == declared {
		return
	}
	for i := range vols {
		if IsNamedVolume(vols[i]) {
			continue
		}
		src := filepath.Clean(vols[i].Source)
		if src == declared {
			vols[i].Source = worldDir
		} else if strings.HasPrefix(src, declared+string(filepath.Separator)) {
			vols[i].Source = filepath.Join(worldDir, src[len(declared):])
		}
	}
}

// Writes TLS cert pair and appends read-only mount
func (c *Client) mountModuleCerts(module *v1.Module, template *v1.ModuleTemplate, cfg *config.Config, vols []*v1.VolumeMount) ([]*v1.VolumeMount, error) {
	if template.CertMountPath == "" || module.CertPem == "" || module.KeyPem == "" {
		return vols, nil
	}
	// Keep parent private and cert subdir readable by container
	base := models.ModuleDataDir(cfg.Storage.DataDir, module.Id)
	if err := os.MkdirAll(base, 0700); err != nil {
		return nil, fmt.Errorf("failed to create module data dir: %w", err)
	}
	dir := filepath.Join(base, "certs")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create module cert dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), []byte(module.CertPem), 0644); err != nil {
		return nil, fmt.Errorf("failed to write module certificate: %w", err)
	}
	// World-readable so any container UID can read key
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), []byte(module.KeyPem), 0644); err != nil {
		return nil, fmt.Errorf("failed to write module key: %w", err)
	}
	return append(vols, &v1.VolumeMount{Source: dir, Target: template.CertMountPath, ReadOnly: true}), nil
}

// Clones volume mounts and substitutes aliases in paths
func (c *Client) resolveVolumes(vols []*v1.VolumeMount, aliasCtx *alias.Context) []*v1.VolumeMount {
	resolved := make([]*v1.VolumeMount, 0, len(vols))
	for _, vol := range vols {
		if vol == nil {
			continue
		}
		clone := proto.Clone(vol).(*v1.VolumeMount)
		clone.Source = alias.Substitute(clone.Source, aliasCtx)
		clone.Target = alias.Substitute(clone.Target, aliasCtx)
		resolved = append(resolved, clone)
	}
	return resolved
}

// Reports whether mount is a named Docker volume
func IsNamedVolume(vol *v1.VolumeMount) bool {
	return strings.EqualFold(strings.TrimSpace(vol.GetType()), "volume")
}

// Alias roots restricted from symlink escapes
var JailedSourceAliases = []string{
	"{{server.data_path}}",
	"{{module.data_path}}",
}

// Rejects bind mounts whose symlinks escape root directories
func checkJailedBinds(resolved []*v1.VolumeMount, roots ...string) error {
	for _, vol := range resolved {
		if vol == nil || vol.Source == "" || IsNamedVolume(vol) {
			continue
		}
		full, err := filepath.Abs(vol.Source)
		if err != nil {
			continue
		}
		for _, root := range roots {
			if root == "" {
				continue
			}
			base, err := filepath.Abs(root)
			if err != nil || !files.Within(base, full) {
				continue
			}
			rel, err := filepath.Rel(base, full)
			if err != nil {
				continue
			}
			if files.LinkEscapes(base, rel) {
				return fmt.Errorf("mount source %q leaves its data directory through a link, an administrator must mount the real path instead", vol.Source)
			}
			break
		}
	}
	return nil
}

// Validates server override bind mounts against symlink escapes
func (c *Client) CheckServerBinds(server *v1.Server, serverConfig *v1.ServerProperties) error {
	aliasCtx := &alias.Context{Server: server, ServerProperties: serverConfig}
	vols := c.resolveVolumes(server.DockerOverrides.GetVolumes(), aliasCtx)
	return checkJailedBinds(vols, server.DataPath)
}

// Validates module bind mounts against symlink escapes
func (c *Client) CheckModuleBinds(module *v1.Module, server *v1.Server, serverConfig *v1.ServerProperties, cfg *config.Config, siblings map[string]*v1.Module) error {
	aliasCtx := &alias.Context{
		Server:           server,
		ServerProperties: serverConfig,
		Module:           module,
		Config:           cfg,
		Modules:          siblings,
	}
	vols := c.resolveVolumes(module.VolumeOverrides, aliasCtx)
	if server != nil {
		resolveWorldSources(vols, server.DataPath)
	}
	return checkJailedBinds(vols, moduleJails(module, server, cfg)...)
}

// Directories module bind mounts must stay inside
func moduleJails(module *v1.Module, server *v1.Server, cfg *config.Config) []string {
	var jails []string
	if cfg != nil {
		jails = append(jails, models.ModuleDataDir(cfg.Storage.DataDir, module.Id))
	}
	if server != nil {
		jails = append(jails, server.DataPath)
	}
	return jails
}

// Converts volume configs to Docker mount specs
func (c *Client) volumesToMounts(volumes []*v1.VolumeMount) []mount.Mount {
	var mounts []mount.Mount

	for _, vol := range volumes {
		// Treat all non-volume mount types as bind mounts
		mountType := mount.TypeBind
		if IsNamedVolume(vol) {
			mountType = mount.TypeVolume
		}

		if vol.Source == "" || vol.Target == "" {
			c.log.Warn("Skipping volume mount with empty source or target: source=%q, target=%q", vol.Source, vol.Target)
			continue
		}

		source := vol.Source
		m := mount.Mount{
			Type:     mountType,
			Source:   source,
			Target:   vol.Target,
			ReadOnly: vol.ReadOnly,
		}
		if mountType == mount.TypeBind {
			// Clean path so dot segments match link validation
			m.Source = TranslateToHostPath(filepath.Clean(source))
			m.BindOptions = &mount.BindOptions{CreateMountpoint: true}
		}

		mounts = append(mounts, m)
	}

	return mounts
}
