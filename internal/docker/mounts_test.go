package docker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/discohaus/discopanel/pkg/logger"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/docker/docker/api/types/mount"
)

func TestVolumeTypeDecidesMountKind(t *testing.T) {
	t.Setenv("DISCOPANEL_HOST_DATA_PATH", "")
	c := &Client{log: logger.New()}
	cases := map[string]mount.Type{
		"":         mount.TypeBind,
		"bind":     mount.TypeBind,
		"x":        mount.TypeBind,
		"tmpfs":    mount.TypeBind,
		"volume":   mount.TypeVolume,
		"Volume":   mount.TypeVolume,
		" VOLUME ": mount.TypeVolume,
	}
	for typ, want := range cases {
		vol := &v1.VolumeMount{Source: "/srv/x/../y", Target: "/t", Type: typ}
		mounts := c.volumesToMounts([]*v1.VolumeMount{vol})
		if len(mounts) != 1 {
			t.Fatalf("type %q: got %d mounts", typ, len(mounts))
		}
		if mounts[0].Type != want {
			t.Errorf("type %q: mounted as %s, want %s", typ, mounts[0].Type, want)
		}
		// Validation and mounting must agree on every type
		if IsNamedVolume(vol) != (want == mount.TypeVolume) {
			t.Errorf("type %q: IsNamedVolume disagrees with the mount kind", typ)
		}
		if want == mount.TypeBind && mounts[0].Source != "/srv/y" {
			t.Errorf("type %q: bind source %q was not cleaned", typ, mounts[0].Source)
		}
	}
}

func TestCheckJailedBinds(t *testing.T) {
	data := filepath.Join(t.TempDir(), "servers", "one")
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "modules"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(data, "link")); err != nil {
		t.Fatal(err)
	}
	c := &Client{log: logger.New()}
	server := &v1.Server{Id: "one", DataPath: data}
	check := func(source, kind string) error {
		server.DockerOverrides = &v1.DockerOverrides{Volumes: []*v1.VolumeMount{{Source: source, Target: "/d", Type: kind}}}
		return c.CheckServerBinds(server, nil)
	}

	allowed := []string{
		"{{server.data_path}}",
		"{{server.data_path}}/modules/new",
		filepath.Join(data, "modules"),
		// Paths outside server data dir are validated on save
		outside,
		"{{server.data_path}}/../shared",
	}
	for _, source := range allowed {
		if err := check(source, ""); err != nil {
			t.Errorf("%q: want allowed, got %v", source, err)
		}
	}
	if err := check("link", "volume"); err != nil {
		t.Errorf("named volume: want allowed, got %v", err)
	}
	denied := []string{
		"{{server.data_path}}/link",
		"{{server.data_path}}/link/etc",
		filepath.Join(data, "link"),
		"{{server.data_path}}/modules/../link",
	}
	for _, source := range denied {
		if err := check(source, ""); err == nil {
			t.Errorf("%q: want rejected", source)
		}
	}

	// Symlink added after creation fails check on next start
	module := &v1.Module{Id: "m1", VolumeOverrides: []*v1.VolumeMount{{Source: "{{server.data_path}}/modules/map/web", Target: "/web"}}}
	if err := c.CheckModuleBinds(module, server, nil, nil, nil); err != nil {
		t.Fatalf("clean module bind: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(data, "modules", "map"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(data, "modules", "map", "web")); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckModuleBinds(module, server, nil, nil, nil); err == nil {
		t.Error("module bind swapped for a link leaving the server must be rejected")
	}
}
