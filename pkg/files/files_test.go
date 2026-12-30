package files

import (
	"archive/zip"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func TestResolveUnderAndLinkEscapes(t *testing.T) {
	base := filepath.Join(t.TempDir(), "server")
	outside := t.TempDir()
	mustWrite(t, filepath.Join(base, "world", "region", "r.mca"), "x")
	mustWrite(t, filepath.Join(base, "config", "a.toml"), "a")

	for _, p := range []string{".", "", "config", "foo/../baz", "brand/new/tree"} {
		if _, err := ResolveUnder(base, p); err != nil {
			t.Errorf("ResolveUnder(%q) rejected: %v", p, err)
		}
	}
	for _, p := range []string{"..", "../x", "foo/../../x", "../" + filepath.Base(base) + "bar"} {
		if got, err := ResolveUnder(base, p); err == nil {
			t.Errorf("ResolveUnder(%q) escaped to %q", p, got)
		}
	}

	for name, target := range map[string]string{
		"abs": outside, "dangling": filepath.Join(outside, "missing"),
		"up": "../..", "inner": "world/region", "chain": "inner",
		"badchain": "dangling", "loop": "loop", "world/back": "../config",
		"world/sneaky": "../abs", "hostonly": "/no/such/path/here",
	} {
		mustSymlink(t, target, filepath.Join(base, name))
	}

	// Reject escaping, chained, and dangling external symlinks
	for _, rel := range []string{"abs", "abs/secret", "dangling", "up", "badchain", "world/sneaky", "hostonly"} {
		if got, err := ResolveUnder(base, rel); err == nil {
			t.Errorf("ResolveUnder(%q) escaped to %q", rel, got)
		}
		if !LinkEscapes(base, rel) {
			t.Errorf("LinkEscapes(%q) = false, want true", rel)
		}
	}
	if !LinkEscapes(base, "loop") || !LinkEscapes(base, "..") || !LinkEscapes(base, "../server2") {
		t.Error("LinkEscapes missed loop or parent traversal")
	}
	for _, rel := range []string{"inner", "inner/new.mca", "chain", "world/back/new.toml"} {
		if _, err := ResolveUnder(base, rel); err != nil || LinkEscapes(base, rel) {
			t.Errorf("internal link %q rejected: %v", rel, err)
		}
	}
}

func TestJailedOpsAndCopyDoNotFollowLinks(t *testing.T) {
	base := filepath.Join(t.TempDir(), "server")
	outside := t.TempDir()
	mustWrite(t, filepath.Join(base, "config", "a.toml"), "a")
	mustWrite(t, filepath.Join(base, "config", "sub", "b.toml"), "b")
	victim := filepath.Join(outside, "keep.txt")
	mustWrite(t, victim, "keep")
	mustSymlink(t, outside, filepath.Join(base, "escape"))
	mustSymlink(t, filepath.Join(outside, "new.txt"), filepath.Join(base, "dangling"))
	mustSymlink(t, "config", filepath.Join(base, "settings"))

	// Copying onto a symlink replaces it without modifying target
	dstLink := filepath.Join(base, "target.jar")
	mustSymlink(t, victim, dstLink)
	if err := CopyFile(filepath.Join(base, "config", "a.toml"), dstLink); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(dstLink); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("CopyFile left symlink at destination: %v %v", info, err)
	}

	upload := filepath.Join(t.TempDir(), "upload.jar")
	mustWrite(t, upload, "jar")
	for _, op := range []struct {
		name string
		err  error
	}{
		{"write escape", WriteFileUnder(base, "escape/x.txt", []byte("x"), 0644)},
		{"write dangling", WriteFileUnder(base, "dangling", []byte("x"), 0644)},
		{"write parent", WriteFileUnder(base, "../x.txt", []byte("x"), 0644)},
		{"move escape", MoveFileUnder(base, "escape/mod.jar", upload)},
		{"copy escape", CopyUnder(base, "config/a.toml", "escape/a.toml")},
		{"rename escape", RenameUnder(base, "config/a.toml", "escape/a.toml")},
		{"mkdir escape", MkdirAllUnder(base, "escape/newdir")},
		{"remove root", RemoveUnder(base, ".")},
	} {
		if op.err == nil {
			t.Errorf("%s should fail", op.name)
		}
	}

	if err := WriteFileUnder(base, "settings/b.toml", []byte("b"), 0644); err != nil {
		t.Fatalf("write inner link: %v", err)
	}
	if err := MoveFileUnder(base, "mods/a.jar", upload); err != nil {
		t.Fatalf("move inner: %v", err)
	}
	if err := CopyUnder(base, "config", "config-copy"); err != nil {
		t.Fatalf("copy tree: %v", err)
	}
	if err := RenameUnder(base, "config-copy", "moved/deep/config"); err != nil {
		t.Fatalf("rename tree: %v", err)
	}
	// Removing a symlink leaves its external target untouched
	if err := RemoveUnder(base, "escape"); err != nil {
		t.Fatalf("remove link: %v", err)
	}
	if _, err := os.Stat(upload); !os.IsNotExist(err) {
		t.Errorf("source still exists after move: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("outside directory modified: %v", entries)
	}
	if data, _ := os.ReadFile(victim); string(data) != "keep" {
		t.Errorf("outside victim modified: %q", data)
	}
}

func TestZipRejectsEscapingLinks(t *testing.T) {
	base := filepath.Join(t.TempDir(), "server")
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "secret.db")
	mustWrite(t, secret, "TOPSECRET")
	mustWrite(t, filepath.Join(base, "worlds", "main", "level.dat"), "level")
	mustWrite(t, filepath.Join(base, "worlds", "main", "region", "r.mca"), "reg")
	mustSymlink(t, secret, filepath.Join(base, "worlds", "main", "leak"))
	mustSymlink(t, secretDir, filepath.Join(base, "worlds", "main", "leakdir"))
	mustSymlink(t, "level.dat", filepath.Join(base, "worlds", "main", "alias.dat"))
	mustSymlink(t, "worlds/main", filepath.Join(base, "world"))
	mustSymlink(t, secretDir, filepath.Join(base, "outside"))

	readZip := func(paths ...string) (map[string]string, error) {
		dest := filepath.Join(t.TempDir(), "out.zip")
		if _, err := CreateZipArchive(paths, base, dest, true); err != nil {
			return nil, err
		}
		zr, err := zip.OpenReader(dest)
		if err != nil {
			t.Fatal(err)
		}
		defer zr.Close()
		got := map[string]string{}
		for _, f := range zr.File {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(rc)
			rc.Close()
			got[f.Name] = string(data)
		}
		return got, nil
	}

	got, err := readZip("world")
	if err != nil {
		t.Fatal(err)
	}
	if got["world/level.dat"] != "level" || got["world/alias.dat"] != "level" {
		t.Errorf("internal entries missing: %v", got)
	}
	for name, body := range got {
		if strings.Contains(body, "TOPSECRET") {
			t.Errorf("entry %s leaked outside file", name)
		}
	}
	for _, bad := range []string{"world/leak", "world/leakdir", "world/leakdir/"} {
		if _, ok := got[bad]; ok {
			t.Errorf("escaping link archived as %s", bad)
		}
	}
	if _, err := readZip("outside"); err == nil {
		t.Error("direct link outside base should fail")
	}
	if _, err := readZip("../outside"); err == nil {
		t.Error("traversal path should fail")
	}
	// Fail archiving when encountering a symlinked subdirectory
	mustSymlink(t, "region", filepath.Join(base, "worlds", "main", "regionlink"))
	if _, err := readZip("world"); err == nil {
		t.Error("symlinked directory inside archive should fail")
	}
}

type zipEntry struct {
	name, body string
	mode       fs.FileMode
}

func writeTestZip(t *testing.T, entries []zipEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0644
		}
		h.SetMode(mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
	return path
}

func TestExtractArchiveSecurity(t *testing.T) {
	// Verify extraction skips symlinks and strips special bits
	archive := writeTestZip(t, []zipEntry{
		{name: "world/level.dat", body: "data"},
		{name: "run.sh", body: "#!/bin/sh", mode: fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky | 0755},
		{name: "evil", body: "/etc", mode: fs.ModeSymlink | 0777},
		{name: "devnull", body: "", mode: fs.ModeDevice | 0600},
	})
	dest := t.TempDir()
	n, err := ExtractArchive(context.Background(), archive, dest, nil)
	if err != nil || n != 2 {
		t.Fatalf("ExtractArchive = (%d, %v), want (2, nil)", n, err)
	}
	for _, skipped := range []string{"evil", "devnull"} {
		if _, err := os.Lstat(filepath.Join(dest, skipped)); !os.IsNotExist(err) {
			t.Errorf("non-regular entry %s should be skipped: %v", skipped, err)
		}
	}
	if info, err := os.Stat(filepath.Join(dest, "run.sh")); err != nil || info.Mode()&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != 0 {
		t.Errorf("special mode bits survived extraction: %v %v", info, err)
	}

	traversal := writeTestZip(t, []zipEntry{{name: "../escaped.txt", body: "x"}})
	if _, err := ExtractArchive(context.Background(), traversal, t.TempDir(), nil); err == nil {
		t.Error("path traversal archive entry should fail")
	}

	// Refuse extracting through an existing escaping symlink directory
	jailedDest := filepath.Join(t.TempDir(), "server")
	outside := t.TempDir()
	if err := os.MkdirAll(jailedDest, 0755); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, outside, filepath.Join(jailedDest, "config"))
	escapeZip := writeTestZip(t, []zipEntry{{name: "config/evil.sh", body: "x"}})
	if _, err := ExtractArchive(context.Background(), escapeZip, jailedDest, nil); err == nil {
		t.Error("extraction through escaping symlink should fail")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("extraction wrote outside destination: %v", entries)
	}
}

func TestExtractArchiveUnderAndBombLimits(t *testing.T) {
	root := filepath.Join(t.TempDir(), "server")
	outside := t.TempDir()
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	srcZip := writeTestZip(t, []zipEntry{{name: "pwn.txt", body: "owned"}})
	data, err := os.ReadFile(srcZip)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"evil.zip", "...zip"} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	mustSymlink(t, outside, filepath.Join(root, "evil"))

	// Refuse symlink destination and parent traversal inside root
	if _, err := ExtractArchiveUnder(context.Background(), root, "evil.zip", "evil", nil); err == nil {
		t.Error("symlink destination should fail")
	}
	if _, err := ExtractArchiveUnder(context.Background(), root, "...zip", "..", nil); err == nil {
		t.Error("parent traversal destination should fail")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("extraction escaped root into outside: %v", entries)
	}
	if n, err := ExtractArchiveUnder(context.Background(), root, "evil.zip", "safe", nil); err != nil || n != 1 {
		t.Fatalf("safe extraction = (%d, %v), want (1, nil)", n, err)
	}

	// Enforce extracted byte and entry count caps
	bigZip := writeTestZip(t, []zipEntry{{name: "bomb.bin", body: strings.Repeat("a", 2048)}})
	bombDest := t.TempDir()
	if _, err := extractArchiveWithLimits(context.Background(), bigZip, bombDest, nil, extractLimits{maxBytes: 1024, maxFiles: 10}); err == nil {
		t.Error("archive exceeding byte cap should fail")
	}
	if _, err := os.Stat(filepath.Join(bombDest, "bomb.bin")); !os.IsNotExist(err) {
		t.Error("partial file from oversized archive should be removed")
	}

	manyZip := writeTestZip(t, []zipEntry{
		{name: "a.txt", body: "1"},
		{name: "b.txt", body: "2"},
		{name: "c.txt", body: "3"},
		{name: "d.txt", body: "4"},
	})
	if _, err := extractArchiveWithLimits(context.Background(), manyZip, t.TempDir(), nil, extractLimits{maxBytes: 1 << 20, maxFiles: 3}); err == nil {
		t.Error("archive exceeding entry cap should fail")
	}
}

func TestFindWorldDirsGuardsRootAndLinks(t *testing.T) {
	data := filepath.Join(t.TempDir(), "server")
	outside := t.TempDir()
	mustWrite(t, filepath.Join(data, "level.dat"), "rootlevel")
	mustWrite(t, filepath.Join(data, "server.properties"), "level-name=.\n")

	if dir, err := FindWorldDir(data); err == nil {
		t.Errorf("level-name=. returned %q, want error", dir)
	}
	if dirs, err := FindWorldDirs(data); err == nil {
		t.Errorf("FindWorldDirs with root level-name returned %v, want error", dirs)
	}

	mustSymlink(t, ".", filepath.Join(data, "self"))
	mustWrite(t, filepath.Join(data, "server.properties"), "level-name=self\n")
	if dir, err := FindWorldDir(data); err == nil {
		t.Errorf("symlink to server root returned %q, want error", dir)
	}

	// Ignore escaping dimension symlink while keeping valid overworld
	mustWrite(t, filepath.Join(data, "server.properties"), "level-name=world\n")
	mustWrite(t, filepath.Join(data, "world", "level.dat"), "ok")
	mustSymlink(t, outside, filepath.Join(data, "world_nether"))
	dirs, err := FindWorldDirs(data)
	if err != nil {
		t.Fatalf("FindWorldDirs failed: %v", err)
	}
	if len(dirs) != 1 || dirs[0] != filepath.Join(data, "world") {
		t.Fatalf("FindWorldDirs = %v, want only overworld", dirs)
	}
}

func TestUserPathsAndArchivesExcludeRuntimeState(t *testing.T) {
    base := t.TempDir()
    secret := filepath.Join(base, ".discopanel", "agent.json")
    mustWrite(t, secret, "private")
    mustWrite(t, filepath.Join(base, "world", ".discopanel", "nested"), "private")
    mustWrite(t, filepath.Join(base, "world", "level.dat"), "level")
    mustSymlink(t, ".discopanel", filepath.Join(base, "state"))
    mustSymlink(t, "../state/agent.json", filepath.Join(base, "world", "alias"))
    mustSymlink(t, ".discopanel/missing", filepath.Join(base, "dangling"))
    mustSymlink(t, "world/level.dat", filepath.Join(base, "level"))
    if err := os.Link(secret, filepath.Join(base, "hardlink")); err != nil { t.Fatal(err) }
    for _, name := range []string{
        ".discopanel", "/.DISCOPANEL/", "world/../.discopanel/agent.json",
        "world/.discopanel/nested", ".discopanel/../world", "a\\.discopanel\\agent.json",
        "world/alias", "state/new", "dangling", "hardlink", "../outside",
    } {
        if _, err := ResolveUserPath(base, name); err == nil { t.Errorf("accepted private path %q", name) }
        if _, err := CreateZipToWriter([]string{name}, base, io.Discard, true); err == nil { t.Errorf("archived private path %q", name) }
    }
    for _, name := range []string{"/world", "level", ".discopanel-old", "world/../server.properties"} {
        if _, err := ResolveUserPath(base, name); err != nil { t.Errorf("rejected %q: %v", name, err) }
    }
    dest := filepath.Join(t.TempDir(), "backup.zip")
    if _, err := CreateZipArchive([]string{"."}, base, dest, true); err != nil { t.Fatal(err) }
    zr, err := zip.OpenReader(dest)
    if err != nil { t.Fatal(err) }
    defer zr.Close()
    var levels int
    for _, f := range zr.File {
        if IsStatePath(f.Name) { t.Errorf("included %s", f.Name) }
        if f.FileInfo().IsDir() { continue }
        rc, err := f.Open()
        if err != nil { t.Fatal(err) }
        body, err := io.ReadAll(rc)
        rc.Close()
        if err != nil || string(body) != "level" { t.Errorf("unexpected entry %s: %q, %v", f.Name, body, err) }
        levels++
    }
    if levels != 2 { t.Errorf("want level.dat and its safe link, got %d files", levels) }
    for _, name := range []string{".discopanel/agent.json", "state/agent.json", "world/.DISCOPANEL/name", "world/alias", "hardlink"} {
        archive := writeTestZip(t, []zipEntry{{name:name, body:"overwritten"}})
        if _, err := ExtractArchive(t.Context(), archive, base, nil); err == nil { t.Errorf("extracted %q", name) }
    }
    if got, err := os.ReadFile(secret); err != nil || string(got) != "private" { t.Fatalf("state changed: %q, %v", got, err) }
}

func TestResolveUserEntryPathSafeAbsoluteLinks(t *testing.T) {
	parent := t.TempDir()
	realBase := filepath.Join(parent, "real-server")
	sibling := filepath.Join(parent, "real-server2")
	aliasBase := filepath.Join(parent, "server-link")

	mustWrite(t, filepath.Join(realBase, "server.properties"), "motd=ok\n")
	mustWrite(t, filepath.Join(realBase, "world", "level.dat"), "level")
	mustWrite(t, filepath.Join(realBase, ".discopanel", "agent.json"), "secret")
	mustWrite(t, filepath.Join(sibling, "other.txt"), "outside")
	if err := os.Link(filepath.Join(realBase, ".discopanel", "agent.json"), filepath.Join(realBase, "agent_hardlink")); err != nil {
		t.Fatal(err)
	}
	mustSymlink(t, realBase, aliasBase)

	for link, target := range map[string]string{
		"abs_alias":          filepath.Join(aliasBase, "server.properties"),
		"abs_real":           filepath.Join(realBase, "server.properties"),
		"abs_dir":            filepath.Join(realBase, "world"),
		"world/abs_nested":   filepath.Join(realBase, "server.properties"),
		"abs_dangling_safe":  filepath.Join(realBase, "missing.txt"),
		"abs_sibling_prefix": filepath.Join(sibling, "other.txt"),
		"abs_dotdot_escape":  realBase + string(filepath.Separator) + ".." + string(filepath.Separator) + "real-server2" + string(filepath.Separator) + "other.txt",
		"abs_via_state":      realBase + string(filepath.Separator) + ".discopanel" + string(filepath.Separator) + ".." + string(filepath.Separator) + "server.properties",
		"abs_state_dir":      filepath.Join(realBase, ".discopanel"),
		"abs_agent":          filepath.Join(realBase, ".discopanel", "agent.json"),
		"abs_hardlink":       filepath.Join(realBase, "agent_hardlink"),
		"abs_loop":           filepath.Join(realBase, "abs_loop"),
	} {
		mustSymlink(t, target, filepath.Join(realBase, link))
	}

	for _, safe := range []string{"abs_alias", "abs_real", "abs_dir", "world/abs_nested", "abs_dangling_safe"} {
		if _, err := ResolveUserEntryPath(aliasBase, safe); err != nil {
			t.Errorf("ResolveUserEntryPath(%q) rejected safe link: %v", safe, err)
		}
		if _, err := ResolveUserPath(aliasBase, safe); err == nil {
			t.Errorf("ResolveUserPath(%q) should still reject absolute symlink", safe)
		}
	}

	for _, blocked := range []string{
		"abs_sibling_prefix",
		"abs_dotdot_escape",
		"abs_via_state",
		"abs_state_dir",
		"abs_agent",
		"abs_hardlink",
		"abs_loop",
		"abs_dir/level.dat",
	} {
		if _, err := ResolveUserEntryPath(aliasBase, blocked); err == nil {
			t.Errorf("ResolveUserEntryPath(%q) accepted unsafe path", blocked)
		}
	}
}
