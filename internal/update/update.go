// Package update self-updates the rtr binary from the prebuilt archives
// published on GitHub Releases. It is used by the `rtr update` command and by a
// non-blocking "update available" check at startup.
package update

import (
	"context"
	"fmt"
	"os"
	"strings"

	su "github.com/creativeprojects/go-selfupdate"

	"github.com/rjayasin/rtr/internal/util"
)

// Slug is the GitHub owner/repo that release archives are fetched from.
const Slug = "rjayasin/rtr"

// Replaced by tests, which must not reach GitHub or overwrite themselves.
var (
	source     su.Source // nil means GitHub
	executable = os.Executable
)

// detect looks up the newest published release, nil if there is none.
func detect(ctx context.Context) (*su.Updater, *su.Release, error) {
	// Validate downloads against the checksums.txt asset GoReleaser publishes.
	// NewUpdater only fails on a bad filter, and there are none.
	up, _ := su.NewUpdater(su.Config{
		Source:    source,
		Validator: &su.ChecksumValidator{UniqueFilename: "checksums.txt"},
	})
	rel, _, err := up.DetectLatest(ctx, su.ParseSlug(Slug))
	return up, rel, err
}

// Latest returns the newest published version and whether it is strictly newer
// than current. Non-release builds (dev/commit-hash versions) never report an
// update so local builds aren't nagged.
func Latest(ctx context.Context, current string) (latest string, newer bool, err error) {
	_, rel, err := detect(ctx)
	if err != nil || rel == nil {
		return "", false, err
	}
	return rel.Version(), isReleaseVersion(current) && rel.GreaterThan(current), nil
}

// Apply replaces the running binary with the latest release when it is newer.
// A non-release build is always updated onto the latest published version.
// It returns the resulting version and whether the binary was replaced. status
// receives human-readable progress messages as each step runs.
func Apply(ctx context.Context, current string, status func(string)) (version string, updated bool, err error) {
	status(fmt.Sprintf("contacting github.com/%s…", Slug))
	up, rel, err := detect(ctx)
	if err != nil {
		return "", false, err
	}
	if rel == nil {
		return "", false, fmt.Errorf("no published release found for %s", Slug)
	}
	if isReleaseVersion(current) && !rel.GreaterThan(current) {
		return rel.Version(), false, nil
	}

	exe, err := executable()
	if err != nil {
		return "", false, err
	}
	status(fmt.Sprintf("latest is %s; downloading %s (%s)…", rel.Version(), rel.AssetName, util.HumanBytes(int64(rel.AssetByteSize))))
	status(fmt.Sprintf("verifying checksum and replacing %s…", exe))
	if err := up.UpdateTo(ctx, rel, exe); err != nil {
		return "", false, err
	}
	return rel.Version(), true, nil
}

// isReleaseVersion reports whether s is exactly a clean release version
// (vX.Y.Z), as opposed to a "dev", commit-hash, or git-describe build
// (v1.1.3-dirty, v1.1.3-5-gabc1234). Those must never be ordered against
// published tags: semver would treat their suffix as a pre-release and rank
// the build below the very tag it was built from, nagging about an "update".
func isReleaseVersion(s string) bool {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts { // every component must be a plain integer
		if p == "" {
			return false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}
