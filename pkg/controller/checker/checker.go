package checker

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/jetstack/version-checker/pkg/api"
	"github.com/jetstack/version-checker/pkg/controller/search"
	"github.com/jetstack/version-checker/pkg/version/semver"
	"github.com/sirupsen/logrus"
)

type Checker struct {
	search search.Searcher
}

type Result struct {
	CurrentVersion string
	LatestVersion  string
	ImageURL       string
	IsLatest       bool
	// Timestamp is the creation time of the currently running image, if it
	// could be found upstream. Zero if the image was not found.
	Timestamp time.Time
	// Available indicates whether the running image was found upstream. Nil
	// means availability could not be determined (a lookup error occurred).
	Available *bool
	// RunningDigest is the digest the container is actually running, taken from
	// the pod container status. It is never inferred from a registry tag.
	RunningDigest string
	// TagDigest is the digest that the tag referenced by the container currently
	// resolves to upstream. It is empty when the reference is pinned by digest
	// or when the upstream digest could not be determined.
	TagDigest string
	// ContentChanged is true when the referenced tag now resolves to a different
	// digest upstream than the one the container is running. This is a content
	// change of an existing tag, not a version upgrade.
	ContentChanged bool
	// Pending is true when the digest the container is actually running could
	// not be determined. In this state nothing can be said about the deployed
	// content or whether it is up to date, so LatestVersion is left empty and
	// IsLatest is false rather than inferring from the tag.
	Pending bool
}

func New(search search.Searcher) *Checker {
	return &Checker{
		search: search,
	}
}

// Container will return the result of the given container's current version, compared to the latest upstream.
func (c *Checker) Container(ctx context.Context, log *logrus.Entry,
	pod *corev1.Pod,
	container *corev1.Container,
	opts *api.Options,
) (*Result, error) {
	// runningDigest is the digest the container is actually running, taken from
	// the pod status. This is the source of truth for what content is deployed;
	// a registry tag must never be used to infer it.
	runningDigest := containerStatusImageSHA(pod, container.Name)

	imageURL, currentTag, currentSHA := urlTagSHAFromImage(container.Image)
	usingSHA, usingTag := len(currentSHA) > 0, len(currentTag) > 0

	// If the digest the container is actually running could not be determined,
	// we cannot say what content is deployed. Report the check as pending rather
	// than inferring from the tag that the registry's latest version is running.
	if len(runningDigest) == 0 {
		currentVersion := currentTag
		if len(currentVersion) == 0 {
			currentVersion = currentSHA
		}
		if opts != nil {
			imageURL = c.overrideImageURL(log, imageURL, opts)
		}
		return &Result{
			CurrentVersion: currentVersion,
			ImageURL:       imageURL,
			Pending:        true,
		}, nil
	}

	if opts.ResolveSHAToTags {

		if opts.OverrideURL != nil && len(*opts.OverrideURL) > 0 {
			imageURL = *opts.OverrideURL
		}
		resolvedTag, err := c.search.ResolveSHAToTag(ctx, imageURL, currentSHA)

		if len(resolvedTag) > 0 && err == nil {
			log.Infof("Successfully resolved tag for sha256: %s at url: %s", currentSHA, imageURL)
			currentTag = resolvedTag
			usingSHA = false
			usingTag = true
		}
	}

	// If using latest or no tag, then compare on SHA
	if c.isLatestOrEmptyTag(currentTag) {
		c.handleLatestOrEmptyTag(log, currentTag, currentSHA, opts)
		usingTag = false
	}

	imageURL = c.overrideImageURL(log, imageURL, opts)

	var result *Result
	var err error
	if opts.UseSHA {
		result, err = c.handleSHA(ctx, imageURL, runningDigest, opts, usingTag, currentTag)
	} else {
		result, err = c.handleSemver(ctx, imageURL, runningDigest, currentTag, usingSHA, opts)
	}
	if err != nil {
		return nil, err
	}

	result.RunningDigest = runningDigest
	// A digest-pinned reference is a fixed investigation: skip the floating tag
	// lookup so it cannot override the running digest.
	c.classifyDigestDrift(ctx, log, imageURL, runningDigest, currentTag, usingSHA, opts, result)

	// Enrich the result with the creation timestamp and availability of the
	// currently running image. This is best-effort: a lookup error must not
	// discard the primary version-check result (availability stays unknown),
	// while a nil image with no error means the running image was not found
	// upstream (unavailable), leaving Timestamp as zero.
	currentImage, err := c.search.CurrentImage(ctx, imageURL, runningDigest, currentTag)
	if err != nil {
		log.WithField("module", "checker").Warnf("failed to look up current image: %s", err)
	} else {
		available := currentImage != nil
		result.Available = &available
		if currentImage != nil {
			result.Timestamp = currentImage.Timestamp
		}
	}

	return result, nil
}

func (c *Checker) handleLatestOrEmptyTag(log *logrus.Entry, currentTag, currentSHA string, opts *api.Options) {
	opts.UseSHA = true
	log.WithField("module", "checker").Debugf("image using %q tag, comparing image SHA %q", currentTag, currentSHA)
}

// classifyDigestDrift records which digest the referenced tag currently
// resolves to upstream and flags when it differs from the digest the container
// is actually running. A digest-pinned reference is treated as an authoritative
// fixed investigation, so a floating tag lookup is never allowed to override
// it.
func (c *Checker) classifyDigestDrift(ctx context.Context, log *logrus.Entry,
	imageURL, runningDigest string, currentTag string, usingSHA bool, opts *api.Options, result *Result,
) {
	// When comparing purely by digest there is no tag reference to drift, and a
	// digest-pinned container is a fixed investigation the floating tag lookup
	// must not override.
	if usingSHA || opts.UseSHA || len(runningDigest) == 0 || len(currentTag) == 0 {
		return
	}

	// A floating "latest"/empty tag moving is expected rather than a content
	// change of a pinned version, and it is already compared by digest.
	if c.isLatestOrEmptyTag(currentTag) {
		return
	}

	// Resolve the digest the *tag* points to now. Passing an empty SHA makes the
	// lookup fall back to the tag name rather than matching the running digest,
	// so a re-pushed tag is still visible here.
	tagImage, err := c.search.CurrentImage(ctx, imageURL, "", currentTag)
	if err != nil {
		log.WithField("module", "checker").Warnf("failed to resolve digest for tag %q: %s", currentTag, err)
		return
	}
	if tagImage == nil || len(tagImage.SHA) == 0 {
		return
	}

	result.TagDigest = tagImage.SHA

	// MatchesSHA also considers manifest-list children, so a platform image
	// running from a multi-arch tag is not mistaken for a content change.
	if tagImage.MatchesSHA(runningDigest) {
		return
	}

	result.ContentChanged = true
	// The same tag now points at different content: this is a content change of
	// the existing tag, not a version upgrade, so it must not be reported as
	// up to date. The flag clears as soon as the container is restarted onto the
	// new digest, since the running digest then matches the tag again.
	result.IsLatest = false
}

func (c *Checker) overrideImageURL(log *logrus.Entry, imageURL string, opts *api.Options) string {
	if opts.OverrideURL != nil && *opts.OverrideURL != imageURL {
		log.Debugf("overriding image URL %s -> %s", imageURL, *opts.OverrideURL)
		return *opts.OverrideURL
	}
	return imageURL
}

func (c *Checker) handleSHA(ctx context.Context, imageURL, statusSHA string, opts *api.Options, usingTag bool, currentTag string) (*Result, error) {
	result, err := c.isLatestSHA(ctx, imageURL, statusSHA, opts)
	if err != nil {
		return nil, err
	}

	if usingTag {
		result.CurrentVersion = fmt.Sprintf("%s@%s", currentTag, result.CurrentVersion)
	}

	return result, nil
}

func (c *Checker) handleSemver(ctx context.Context, imageURL, statusSHA, currentTag string, usingSHA bool, opts *api.Options) (*Result, error) {
	currentImage := semver.Parse(currentTag)
	latestImage, isLatest, err := c.isLatestSemver(ctx, imageURL, statusSHA, currentImage, opts)
	if err != nil {
		return nil, err
	}

	latestVersion := latestImage.Tag
	if usingSHA && !strings.Contains(latestVersion, "@") && latestImage.SHA != "" {
		latestVersion = fmt.Sprintf("%s@%s", latestVersion, latestImage.SHA)
	}

	if strings.Contains(latestVersion, "@") {
		currentTag = fmt.Sprintf("%s@%s", currentTag, statusSHA)
	}

	return &Result{
		CurrentVersion: currentTag,
		LatestVersion:  latestVersion,
		IsLatest:       isLatest,
		ImageURL:       imageURL,
	}, nil
}

// isLatestOrEmptyTag will return true if the given tag is "" or "latest".
func (c *Checker) isLatestOrEmptyTag(tag string) bool {
	return tag == "" || tag == "latest"
}

// isLatestSemver will return the latest image, and whether the given image is the latest.
func (c *Checker) isLatestSemver(ctx context.Context, imageURL, currentSHA string, currentImage *semver.SemVer, opts *api.Options) (*api.ImageTag, bool, error) {
	latestImage, err := c.search.LatestImage(ctx, imageURL, opts)
	if err != nil {
		return nil, false, err
	}

	// latestImage is shared through the search cache: work on a copy so the
	// cached tag is never mutated (which would corrupt later lookups).
	result := *latestImage
	latestImage = &result

	latestImageV := semver.Parse(latestImage.Tag)

	var isLatest bool

	// If current image not less than latest, is latest
	if !currentImage.LessThan(latestImageV) {
		isLatest = true
	}

	// If using the same image version,
	// but the SHA has been updated upstream,
	// mark not latest
	if currentImage.Equal(latestImageV) &&
		!latestImage.MatchesSHA(currentSHA) {
		isLatest = false
		if latestImage.SHA != "" {
			// Add the SHA as a prefix to identify that it has been updated!
			latestImage.Tag = fmt.Sprintf("%s@%s", latestImage.Tag, latestImage.SHA)
		} else {
			for _, child := range latestImage.Children {
				// Take first child's SHA for latest image tag
				if child.SHA != currentSHA {
					latestImage.Tag = fmt.Sprintf("%s@%s", latestImage.Tag, child.SHA)
					break
				}
			}
		}
	}

	return latestImage, isLatest, nil
}

// isLatestSHA will return the the result of whether the given image is the latest, according to image SHA.
func (c *Checker) isLatestSHA(ctx context.Context, imageURL, currentSHA string, opts *api.Options) (*Result, error) {
	latestImage, err := c.search.LatestImage(ctx, imageURL, opts)
	if err != nil {
		return nil, err
	}

	var (
		isLatest      bool
		latestVersion string
	)

	if latestImage.SHA != "" {
		isLatest = latestImage.SHA == currentSHA
		latestVersion = latestImage.SHA
	}

	for _, child := range latestImage.Children {
		if child.SHA == currentSHA {
			isLatest = true
			latestVersion = child.SHA
			break
		}
	}

	if len(latestImage.Tag) > 0 && latestVersion != "" {
		latestVersion = fmt.Sprintf("%s@%s", latestImage.Tag, latestVersion)
	}

	return &Result{
		CurrentVersion: currentSHA,
		LatestVersion:  latestVersion,
		IsLatest:       isLatest,
		ImageURL:       imageURL,
	}, nil
}

func (c *Checker) Search() search.Searcher {
	return c.search
}
