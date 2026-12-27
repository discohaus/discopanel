// Release and CI build lookups shared by loader installers
package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/discohaus/discopanel/pkg/hub"
	"github.com/discohaus/discopanel/pkg/indexers"
	v1 "github.com/discohaus/discopanel/pkg/proto/discopanel/v1"
	"github.com/discohaus/discopanel/pkg/runtimespec"
)

// Releases requested per GitHub listing page
const githubPageSize = 100

// Listing pages scanned before giving up on a match
const githubMaxPages = 5

// Downloadable file attached to a GitHub release
type githubAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Digest string `json:"digest"`
}

// Published GitHub release with its assets
type githubRelease struct {
	Tag        string        `json:"tag_name"`
	Prerelease bool          `json:"prerelease"`
	Draft      bool          `json:"draft"`
	Assets     []githubAsset `json:"assets"`
}

// Builds the REST base for one repository
func githubRepoURL(repo string) string {
	return hub.GitHubAPI() + "/repos/" + repo
}

// Fetches the newest stable release of a repository
func (p *Provisioner) githubLatestRelease(ctx context.Context, repo string) (*githubRelease, error) {
	var release githubRelease
	if err := p.getJSON(ctx, githubRepoURL(repo)+"/releases/latest", &release); err != nil {
		return nil, githubError(err)
	}
	return &release, nil
}

// Lists one page of releases newest first
func (p *Provisioner) githubReleases(ctx context.Context, repo string, page int) ([]githubRelease, error) {
	var releases []githubRelease
	listURL := fmt.Sprintf("%s/releases?per_page=%d&page=%d", githubRepoURL(repo), githubPageSize, page)
	if err := p.getJSON(ctx, listURL, &releases); err != nil {
		return nil, githubError(err)
	}
	return releases, nil
}

// Explains anonymous GitHub rate limiting in plain words
func githubError(err error) error {
	var apiErr *indexers.IndexerError
	if !errors.As(err, &apiErr) {
		return err
	}
	if apiErr.Kind == indexers.ErrRateLimit || (apiErr.Kind == indexers.ErrAuth && strings.Contains(apiErr.Body, "rate limit")) {
		return fmt.Errorf("GitHub is rate limiting release lookups from this address, try again within the hour: %w", err)
	}
	return err
}

// Finds the first asset accepted by match
func (r *githubRelease) asset(match func(name string) bool) *githubAsset {
	for i := range r.Assets {
		if match(r.Assets[i].Name) {
			return &r.Assets[i]
		}
	}
	return nil
}

// Converts the published asset digest into a checksum
func (a *githubAsset) checksum() *checksum {
	if value, ok := strings.CutPrefix(a.Digest, "sha256:"); ok && value != "" {
		return &checksum{algo: "sha256", value: value}
	}
	return nil
}

// Turns a release asset into a downloadable server jar
func (a *githubAsset) serverJar() serverJar {
	return serverJar{name: a.Name, url: a.URL, sum: a.checksum()}
}

// File produced by a Jenkins build
type jenkinsArtifact struct {
	FileName     string `json:"fileName"`
	RelativePath string `json:"relativePath"`
}

// Finished Jenkins build with its artifacts
type jenkinsBuild struct {
	Number    int               `json:"number"`
	Result    string            `json:"result"`
	Artifacts []jenkinsArtifact `json:"artifacts"`
}

// Lists every build of a Jenkins job with artifacts
func (p *Provisioner) jenkinsBuilds(ctx context.Context, base, job string) ([]jenkinsBuild, error) {
	var listing struct {
		Builds []jenkinsBuild `json:"allBuilds"`
	}
	tree := url.QueryEscape("allBuilds[number,result,artifacts[fileName,relativePath]]")
	listURL := fmt.Sprintf("%s/job/%s/api/json?tree=%s", base, url.PathEscape(job), tree)
	if err := p.getJSON(ctx, listURL, &listing); err != nil {
		return nil, err
	}
	return listing.Builds, nil
}

// Finds the newest successful build artifact accepted by match
func pickJenkinsArtifact(builds []jenkinsBuild, match func(name string) bool) (*jenkinsBuild, *jenkinsArtifact) {
	var build *jenkinsBuild
	var artifact *jenkinsArtifact
	for i := range builds {
		if builds[i].Result != "SUCCESS" || (build != nil && builds[i].Number < build.Number) {
			continue
		}
		for j := range builds[i].Artifacts {
			if match(builds[i].Artifacts[j].FileName) {
				build, artifact = &builds[i], &builds[i].Artifacts[j]
				break
			}
		}
	}
	return build, artifact
}

// Builds the download URL for a build artifact
func jenkinsArtifactURL(base, job string, number int, relPath string) string {
	segments := strings.Split(relPath, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return fmt.Sprintf("%s/job/%s/%d/artifact/%s", base, url.PathEscape(job), number, strings.Join(segments, "/"))
}

// Signals that upstream offers nothing to install here
type noBuildError struct {
	reason string
}

func (e *noBuildError) Error() string {
	return e.reason
}

// Builds the error for versions upstream never published
func noBuildf(format string, args ...any) error {
	return &noBuildError{reason: fmt.Sprintf(format, args...)}
}

// Reports whether an upstream answered not found
func isNotFound(err error) bool {
	var apiErr *indexers.IndexerError
	return errors.As(err, &apiErr) && apiErr.Kind == indexers.ErrNotFound
}

// Resolves an absolute or site relative download reference
func resolveRef(base, ref string) (string, error) {
	origin, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	target, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return origin.ResolveReference(target).String(), nil
}

// Reduces a Minecraft version to its first two segments
func minorLine(mcVersion string) string {
	segments := strings.Split(mcVersion, ".")
	if len(segments) > 2 {
		segments = segments[:2]
	}
	return strings.Join(segments, ".")
}

// Remote server jar with optional integrity checksum
type serverJar struct {
	name string
	url  string
	sum  *checksum
}

// Downloads a runnable server jar and records its launch
func (p *Provisioner) installServerJar(ctx context.Context, server *v1.Server, loader v1.ModLoader, jar serverJar, loaderVersion string) (*Result, error) {
	name, err := p.fetchServerJar(ctx, server, loader, jar)
	if err != nil {
		return nil, err
	}
	return p.finishLaunch(server, jarLaunch(name), loader, loaderVersion, server.McVersion)
}

// Downloads a server jar into the data directory root
func (p *Provisioner) fetchServerJar(ctx context.Context, server *v1.Server, loader v1.ModLoader, jar serverJar) (string, error) {
	name, err := safePlainFilename(jar.name)
	if err != nil || !strings.EqualFold(filepath.Ext(name), ".jar") {
		return "", fmt.Errorf("upstream offered %q, which is not a usable server jar name", jar.name)
	}
	p.progress(server, "downloading %s...", name)
	if err := p.download(ctx, jar.url, joinData(server.DataPath, name), jar.sum, nil, p.reporter(server, name)); err != nil {
		return "", err
	}
	p.dropSupersededJar(server, loader, name)
	return name, nil
}

// Removes the prior launch jar a newer build replaced
func (p *Provisioner) dropSupersededJar(server *v1.Server, loader v1.ModLoader, jar string) {
	previous, err := runtimespec.ReadLaunchSpec(server.DataPath)
	if err != nil || previous.Kind != v1.LaunchKind_LAUNCH_KIND_JAR || previous.Loader != loader {
		return
	}
	if previous.Jar == "" || previous.Jar == jar || strings.Contains(previous.Jar, "/") {
		return
	}
	if os.Remove(joinData(server.DataPath, previous.Jar)) == nil {
		p.progress(server, "removed superseded %s", previous.Jar)
	}
}
