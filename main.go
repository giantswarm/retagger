// Package main is the retagger program.
//
// The program provides three commands:
//   - `retagger run` - Performs retagging / renaming of the images defined in images/renamed-images.yaml.
//   - `retagger filter <path>` - Processes skopeo YAML files in images/skopeo-* and creates a
//     list of image syncing tasks to be performed. This is simple copying of images from one
//     repository to another.
//   - `retagger sign <path>` - Signs the images a skopeo YAML file or a renamed-images file
//     governs at the destination registry with cosign keyless signing under the CircleCI job's
//     OIDC identity (see sign.go). `retagger run --sign` signs each tag right after its copy.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/sirupsen/logrus"
	flag "github.com/spf13/pflag"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"
	"gopkg.in/yaml.v3"
)

var (
	// skopeo v1.22 logged through logrus and quoted the reference, v1.25 logs
	// through slog and does not.
	skopeoSyncOutputPattern = regexp.MustCompile(`Would have copied image.*? from="?docker://(.*?)[@:]([^"\s]+)`)
	temporaryWorkingDir     = path.Join(os.TempDir(), "retagger")

	flagFile             string
	flagLogLevel         string
	flagExecutorCount    int
	flagExecutorID       int
	flagSkipExistingTags bool
	flagSign             bool
	flagRegistry         string
	flagSignWorkers      int

	logStdOut = logrus.New()
	logStdErr = logrus.New()
)

const (
	renamedImagesFile  = "images/renamed-images.yaml"
	dockerTransport    = "docker://"
	filteredFileSuffix = ".filtered"
	// recordFileSuffix names the file `retagger run` writes beside a renamed-images
	// file: one "<digest> <reference>" line per tag the run copied to AzureCR, the
	// format of `skopeo sync --digestfile`, for the `mirror-to-aliyun` CircleCI job
	// to copy on to Aliyun.
	recordFileSuffix = ".copied"

	aliyunURL = "giantswarm-registry.cn-shanghai.cr.aliyuncs.com/giantswarm"
	azureURL  = "gsoci.azurecr.io/giantswarm"
)

// RenamedImage represents a set of rules used to rebuild/retag multiple tags of
// the same image that match the specified tag pattern.
type RenamedImage struct {
	// Image is the full name of the image to pull.
	// Example: "alpine", "docker.io/giantswarm/app-operator", or
	// "ghcr.io/fluxcd/kustomize-controller"
	Image string `yaml:"image"`
	// TagOrPattern is used to filter image tags. All tags matching the pattern
	// will be retagged. Required if SHA is specified.
	// Example: "v1.[234].*" or ".*-stable"
	TagOrPattern string `yaml:"tag_or_pattern,omitempty"`
	// SHA is used to filter image tags. If SHA is specified, it will take
	// precedence over TagOrPattern. However TagOrPattern is still required!
	// Example: 234cb88d3020898631af0ccbbcca9a66ae7306ecd30c9720690858c1b007d2a0
	SHA string `yaml:"sha,omitempty"`
	// Semver is used to filter image tags by semantic version constraints. All
	// tags satisfying the constraint will be retagged.
	Semver string `yaml:"semver,omitempty"`
	// Filter is a regexp pattern used to extract a part of the tag for Semver
	// comparison. First matched group will be supplied for semver comparison.
	// Example:
	//   Filter: "(.+)-alpine"  ->  Image tag: "3.12-alpine" -> Comparison: "3.12>=3.10"
	//   Semver: ">= 3.10"          Extracted group: "3.12"
	Filter string `yaml:"filter,omitempty"`
	// AddTagSuffix is an extra string to append to the tag.
	// Example: "giantswarm", the tag would become "<tag>-giantswarm"
	AddTagSuffix string `yaml:"add_tag_suffix,omitempty"`
	// OverrideRepoName allows user to rewrite the name of the image entirely.
	// Example: "alpinegit", so "alpine" would become
	// "gsoci.azurecr.io/giantswarm/alpinegit". A slash keeps a nested path:
	// "kagent/controller" becomes "gsoci.azurecr.io/giantswarm/kagent/controller".
	OverrideRepoName string `yaml:"override_repo_name,omitempty"`
	// StripSemverPrefix removes the initial 'v' in 'v1.2.3' if enabled. Works
	// only when Semver is defined.
	StripSemverPrefix bool `yaml:"strip_semver_prefix,omitempty"`
}

func (img *RenamedImage) Validate() error {
	if img.TagOrPattern == "" && img.SHA == "" && img.Semver == "" {
		return fmt.Errorf("neither %q, %q, nor %q specified", "tag_or_pattern", "semver", "sha")
	}
	if img.SHA != "" && img.TagOrPattern == "" {
		return fmt.Errorf("%q has to be specified when using %q", "tag_or_pattern", "sha")
	}
	if img.Semver != "" && (img.SHA != "" || img.TagOrPattern != "") {
		return fmt.Errorf("%q defined, %q and %q are redundant and will not be used", "semver", "tag_or_pattern", "sha")
	}
	if img.Filter != "" && img.Semver == "" {
		return fmt.Errorf("cannot use %q without a defined %q", "filter", "semver")
	}
	if img.Semver == "" && img.StripSemverPrefix {
		return fmt.Errorf("cannot strip semver prefix when %q is not defined", "semver")
	}
	return nil
}

// DestinationName is the repository the image is copied to under the
// destination registry's namespace: the override, else the source's basename.
func (img *RenamedImage) DestinationName() string {
	if img.OverrideRepoName != "" {
		return img.OverrideRepoName
	}
	return imageBaseName(img.Image)
}

// DestinationTag is the tag a source tag is copied to: the suffix appended and,
// for a semver rule that says so, the 'v' prefix stripped.
func (img *RenamedImage) DestinationTag(tag string) string {
	if img.AddTagSuffix != "" {
		tag = tag + "-" + img.AddTagSuffix
	}
	if img.Semver != "" && img.StripSemverPrefix {
		tag = strings.TrimPrefix(tag, "v")
	}
	return tag
}

// tagSigner signs one destination reference; *signer implements it, a test
// can record calls instead.
type tagSigner interface {
	Sign(image string) signOutcome
}

// copyFn copies one reference to one destination; a test replaces it.
var copyFn = copyImage

// recordCopy notes one reference this run copied to AzureCR and the digest the
// copy wrote there. commandRun points it at the run's record file; it does
// nothing otherwise, and a test replaces it.
var recordCopy = func(digest, image string) {}

// copyTag copies one source reference to its destination in AzureCR, records it,
// and signs it when a signer is given. A copy that failed is logged by copyImage,
// and is neither recorded nor signed.
//
// This used to push the same tag to the Aliyun mirror at the same time, from
// whichever CircleCI cloud runner happened to run the job. That push crossed the
// Pacific and had to be bounded by a timeout of its own to stop a stalled mirror
// from holding the job until CircleCI killed it -- which left the AzureCR copy
// unsigned. The mirror is now fed from the record this writes: `mirror-to-aliyun`
// copies AzureCR -> Aliyun from a runner inside China, where the hop is short.
func (img *RenamedImage) copyTag(source, destinationTag string, signer tagSigner) {
	azure := fmt.Sprintf("%s/%s:%s", azureURL, img.DestinationName(), destinationTag)

	digest, err := copyFn(source, dockerTransport+azure, 0)
	if err != nil {
		return
	}
	recordCopy(digest, azure)
	if signer != nil {
		signer.Sign(azure)
	}
}

// RetagUsingSHA pulls an image matching the SHA, retags, and pushes it to AzureCR and Aliyun.
// Any optional parameters configured will be applied as well, e.g. tag suffix.
// The pushed image will be tagged with the value of image.TagOrPattern. The
// AzureCR copy is signed when a signer is given.
func (img *RenamedImage) RetagUsingSHA(signer *signer) {
	destinationTag := img.DestinationTag(img.TagOrPattern)
	if flagSkipExistingTags && img.pinnedEverywhere(destinationTag) {
		logrus.Debugf("%q already serves %q at sha256:%s everywhere, nothing to copy", img.Image, destinationTag, img.SHA)
		return
	}
	// We'll use skopeo copy for this, because it's awesome.
	source := fmt.Sprintf("%s%s@sha256:%s", dockerTransport, img.Image, img.SHA)
	img.copyTag(source, destinationTag, signer)
}

// pinnedEverywhere tells whether every destination registry already serves the
// pinned digest under the destination tag, so the rule has nothing to copy.
//
// A pinned rule names one immutable image, so unlike a tag rule there is nothing
// to list: resolving the destination tag to a digest and comparing answers it.
// `skopeo copy --all` preserves manifests, so a copy of this rule leaves the
// destination serving the very digest the rule pins.
//
// Both registries are checked, and any failure to resolve counts as not pinned.
// Checking only AzureCR would strand Aliyun: a tag already at AzureCR would stop
// being copied, so it would never be recorded, and the mirror job would never
// carry it across. Erring towards a copy costs a repeat of work skopeo mostly
// skips; erring the other way loses the image.
func (img *RenamedImage) pinnedEverywhere(destinationTag string) bool {
	want := "sha256:" + img.SHA
	for _, registry := range []string{azureURL, aliyunURL} {
		image := fmt.Sprintf("%s/%s:%s", registry, img.DestinationName(), destinationTag)
		got, err := manifestDigest(image)
		if err != nil {
			if !errors.Is(err, errManifestUnknown) {
				logrus.Warnf("error resolving %q, copying anyway: %s", image, err)
			}
			return false
		}
		if got != want {
			return false
		}
	}
	return true
}

// RetagUsingTags finds all tags matching the img.TagOrPattern or
// img.Semver, retags, and pushes them to AzureCR and Aliyun.
// Any optional parameters configured will be applied as well, e.g. tag suffix.
// Each AzureCR copy is signed when a signer is given.
func (img *RenamedImage) RetagUsingTags(signer *signer) error {
	tags, err := img.SourceTags()
	if err != nil {
		return err
	}

	// Exclude tags existing in all registries
	if flagSkipExistingTags {
		azureTags, err := listTags(fmt.Sprintf("%s/%s", azureURL, img.DestinationName()))
		if err != nil {
			logrus.Warnf("error getting AzureCR tags: %s", err)
		}
		aliyunTags, err := listTags(fmt.Sprintf("%s/%s", aliyunURL, img.DestinationName()))
		if err != nil {
			logrus.Warnf("error getting Aliyun tags: %s", err)
		}
		tags = img.FindMissingTags(tags, azureTags, aliyunTags)
		logrus.Infof("Found %d missing tags for image %q", len(tags), img.Image)
	}

	for _, tag := range tags {
		// We'll use skopeo copy for this, because it's awesome.
		source := fmt.Sprintf("%s%s:%s", dockerTransport, img.Image, tag)
		img.copyTag(source, img.DestinationTag(tag), signer)
	}
	return nil
}

// SourceTags lists the tags of the source image the rule selects: every tag
// the registry has, filtered by TagOrPattern or Semver+Filter.
func (img *RenamedImage) SourceTags() ([]string, error) {
	tags, err := listTags(img.Image)
	if err != nil {
		return nil, err
	}
	tags, err = img.FilterTags(tags)
	if err != nil {
		return nil, fmt.Errorf("error filtering tags: %w", err)
	}
	return tags, nil
}

// DestinationReferences lists the references the rule governs at the
// destination registry (registry/namespace/name:tag): one for a SHA rule,
// one per selected source tag otherwise.
func (img *RenamedImage) DestinationReferences(registry string) ([]string, error) {
	if img.SHA != "" {
		return []string{fmt.Sprintf("%s/%s:%s", registry, img.DestinationName(), img.DestinationTag(img.TagOrPattern))}, nil
	}
	tags, err := img.SourceTags()
	if err != nil {
		return nil, err
	}
	references := make([]string, 0, len(tags))
	for _, tag := range tags {
		references = append(references, fmt.Sprintf("%s/%s:%s", registry, img.DestinationName(), img.DestinationTag(tag)))
	}
	return references, nil
}

// FilterTags returns a trimmed down list of tags, based on defined rules. It
// uses either a TagOrPattern, or Semver+Filter fields, whichever are defined.
// Validate() function guarantees that only one method can be available at any
// given time.
func (img *RenamedImage) FilterTags(tags []string) ([]string, error) {
	var filteredTags []string

	// Filter by TagOrPattern...
	if img.TagOrPattern != "" {
		pattern, err := regexp.Compile(img.TagOrPattern)
		if err != nil {
			return filteredTags, fmt.Errorf("error compiling regexp pattern %q: %w", img.TagOrPattern, err)
		}

		for _, tag := range tags {
			if pattern.MatchString(tag) {
				filteredTags = append(filteredTags, tag)
			}
		}

		return filteredTags, nil
	}

	// or by Semver (with Filter, if defined)
	constraint, err := semver.NewConstraint(img.Semver)
	if err != nil {
		return filteredTags, fmt.Errorf("error compiling semver constraint %q: %w", img.Semver, err)
	}
	var filter *regexp.Regexp
	if img.Filter != "" {
		f, err := regexp.Compile(img.Filter)
		if err != nil {
			return filteredTags, fmt.Errorf("error compiling semver filter %q: %w", img.Filter, err)
		}
		filter = f
	}

	for _, tag := range tags {
		semverToCompare := tag
		if filter != nil {
			matches := filter.FindAllStringSubmatch(tag, 1)
			// Tag does not match filter at all. This happens in repos/images
			// with multiple tagging formats.
			if len(matches) == 0 {
				continue
			}
			// Version subgroup not found. This may be concerning if the filter
			// is defined, but without any subgroups, hence the error message.
			if len(matches[0]) < 2 {
				logrus.Warnf("tag %q matched the pattern %q, but no groups were found", tag, filter.String())
				continue
			}
			// Always select the first subgroup
			semverToCompare = matches[0][1]
		}

		version, err := semver.NewVersion(semverToCompare)
		if err != nil {
			logrus.Tracef("image %q's tag (or its portion) %q is not a semantic version", img.Image, semverToCompare)
			continue
		}

		if constraint.Check(version) {
			filteredTags = append(filteredTags, tag)
		}
	}

	return filteredTags, nil
}

// findMissingTags returns a list of items of the 'tags' slice that are missing
// from at least one of the 'present' slices.
func (img *RenamedImage) FindMissingTags(tags []string, present ...[]string) []string {
	var filteredTags []string
	for _, tag := range tags {
		tagIsMissing := false
		destinationTag := img.DestinationTag(tag)

		for _, existingTags := range present {
			if !slices.Contains(existingTags, destinationTag) {
				tagIsMissing = true
				break
			}
		}

		// We always want to attempt to sync these mutable tags
		if tag == "latest" || tag == "develop" || tag == "debug" {
			logrus.Tracef("image %s has a mutable tag (%s) so considering it missing", img.Image, tag)
			tagIsMissing = true
		}

		if tagIsMissing {
			filteredTags = append(filteredTags, tag)
		}
	}
	return filteredTags
}

// skopeoTagList is used to unmarshal `skopeo list-tags` command output.
type skopeoTagList struct {
	Tags []string `yaml:"Tags"`
}

// skopeoFile is used to un/marshal YAML file format used by `skopeo sync`.
// Only partial support is implemented, since we don't need the full functionality.
// docs: https://github.com/containers/skopeo/blob/main/docs/skopeo-sync.1.md#yaml-file-content-used-source-for---src-yaml
type skopeoFile map[string]skopeoFileRegistry

type skopeoFileRegistry struct {
	// Images is a map of ImageName -> []Tags
	Images map[string][]string `yaml:"images"`
}

// listTags gets a list of available tags for a given registry+image, for
// example 'gsoci.azurecr.io/giantswarm/curl'.
func listTags(image string) ([]string, error) {
	var tags []string
	var err error

	for attempt := 0; attempt < 3; attempt++ {
		attemptLogger := logStdOut.WithField("attempt", attempt+1)

		c, stdout, stderr := command("skopeo", "list-tags", dockerTransport+image)
		err = c.Run()
		if err != nil && strings.Contains(stderr.String(), "repository name not known to registry") {
			// This image has never been pushed to registry - has no synced tags.
			return tags, nil
		} else if err != nil && strings.Contains(stderr.String(), "name unknown") {
			// This image has never been pushed to registry - has no synced tags.
			return tags, nil
		} else if err != nil {
			err = fmt.Errorf("error listing tags for %q: %w\n%s", image, err, stderr.String())
			attemptLogger.Warn(err)
			continue
		}

		stl := skopeoTagList{
			Tags: []string{},
		}
		err = yaml.Unmarshal(stdout.Bytes(), &stl)
		if err != nil {
			err = fmt.Errorf("error listing tags for %q: %w\n%s", image, err, stderr.String())
			attemptLogger.Warn(err)
			continue
		}

		tags = stl.Tags
		break
	}

	if err != nil {
		return []string{}, err
	}
	return tags, nil
}

// imageBaseName is a helper function extracting base image name.
// Example: "registry.k8s.io/kube-apiserver" -> "kube-apiserver"
func imageBaseName(name string) string {
	if !strings.ContainsRune(name, '/') {
		return name
	}
	elems := strings.Split(name, "/")
	return elems[len(elems)-1]
}

// copyImage is a helper function used to invoke `skopeo copy`. Please note the
// `--all`, which makes skopeo include ALL SHAs included in the tag's digest,
// ensuring builds for all available platforms. A failed copy is logged and
// returned; it does not fail the run.
// copyImage copies source to destination with skopeo, every platform of an
// index, the digests preserved. A timeout above zero bounds the whole command
// (skopeo --command-timeout); zero leaves it unbounded. It returns the digest of
// the manifest written to destination (skopeo --digestfile).
func copyImage(source, destination string, timeout time.Duration) (string, error) {
	digestFile, err := os.CreateTemp(temporaryWorkingDir, "digest-")
	if err != nil {
		logrus.Errorf("error creating the digest file for copying %q to %q: %v", source, destination, err)
		return "", err
	}
	_ = digestFile.Close()
	defer func() { _ = os.Remove(digestFile.Name()) }()

	args := []string{}
	if timeout > 0 {
		args = append(args, "--command-timeout", timeout.String())
	}
	args = append(args, "copy", "--all", "--retry-times", "3", "--digestfile", digestFile.Name(), source, destination)
	c, _, stderr := command("skopeo", args...)
	logrus.Debugf("copying %q to %q", source, destination)
	if err := c.Run(); err != nil {
		logrus.Errorf("error copying %q to %q: %v\n%s", source, destination, err, stderr.String())
		return "", err
	}
	digest, err := os.ReadFile(digestFile.Name())
	if err != nil {
		logrus.Errorf("error reading the digest of %q: %v", destination, err)
		return "", err
	}
	logrus.Debugf("copied %q to %q", source, destination)
	return strings.TrimSpace(string(digest)), nil
}

// command is a helper function so I don't have to manually plug bytes.Buffer
// into command streams every time ;_;
func command(name string, args ...string) (*exec.Cmd, *bytes.Buffer, *bytes.Buffer) {
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	c := exec.Command(name, args...) // #nosec G204 -- callers name a fixed binary (skopeo, docker, cosign, circleci); only the arguments are computed
	c.Stdout = stdout
	c.Stderr = stderr
	return c, stdout, stderr
}

func init() {
	flag.StringVar(&flagFile, "filename", renamedImagesFile, "Sets the file to use for renaming")
	flag.StringVar(&flagLogLevel, "log-level", "debug", "Sets log level")
	// `retagger run` flags
	flag.IntVar(&flagExecutorCount, "executor-count", 1, "Number of executors in a parallelized run. Used with 'retagger run' and, for a renamed-images file, 'retagger sign'.")
	flag.IntVar(&flagExecutorID, "executor-id", 0, "ID of the executor in a parallelized run. Used with 'retagger run' and, for a renamed-images file, 'retagger sign'.")
	flag.BoolVar(&flagSkipExistingTags, "skip-existing-tags", true, "Skip tags which are already present in the target container registry. Used with 'retagger run'.")
	flag.BoolVar(&flagSign, "sign", false, "Sign every tag copied to AzureCR right after the copy, with cosign keyless signing under the CircleCI job's OIDC identity. Used with 'retagger run'.")
	// `retagger sign` flags
	flag.StringVar(&flagRegistry, "registry", azureURL, "Registry and namespace whose mirrored images are signed. Used with 'retagger sign'.")
	flag.IntVar(&flagSignWorkers, "sign-workers", 4, "Number of images signed concurrently. Used with 'retagger sign'.")
	flag.Parse()

	logrus.SetFormatter(&logrus.TextFormatter{})
	logrus.SetLevel(logrus.DebugLevel)

	logStdOut.SetFormatter(&logrus.TextFormatter{})
	logStdOut.SetLevel(logrus.DebugLevel)

	lvl, err := logrus.ParseLevel(flagLogLevel)
	if err != nil {
		logrus.Warnf("could not parse log level %q, defaulting to %q", flagLogLevel, logrus.DebugLevel.String())
	} else {
		logrus.SetLevel(lvl)
	}

	logStdOut.SetLevel(lvl)
	logStdOut.Out = os.Stdout
	logStdErr.Out = os.Stderr
}

// validateExecutorFlags checks the sharding flags `retagger run` and, for a
// renamed-images file, `retagger sign` share.
func validateExecutorFlags() {
	if flagExecutorCount < 1 {
		logrus.Fatalf("%q cannot be lower than 1", "executor-count")
	}
	if flagExecutorID < 0 || flagExecutorID >= flagExecutorCount {
		logrus.Fatalf("%q flag has to be greater than 0 and lower than %q", "executor-id", "executor-count")
	}
	if flagExecutorCount > 10 {
		logrus.Warnf("%q is set to %d, are you sure that's on purpose?", "executor-count", flagExecutorCount)
	}
}

// executorOwns tells whether the rule at index i of a renamed-images file is
// this executor's share of the work.
func executorOwns(i int) bool {
	return i%flagExecutorCount == flagExecutorID
}

// loadRenamedImages reads the rules of a renamed-images file.
func loadRenamedImages(filePath string) ([]RenamedImage, error) {
	b, err := os.ReadFile(filepath.Clean(filePath))
	if err != nil {
		return nil, fmt.Errorf("error reading %q: %w", filePath, err)
	}
	var renamedImages []RenamedImage
	if err := yaml.Unmarshal(b, &renamedImages); err != nil {
		return nil, fmt.Errorf("error unmarshaling %q: %w", filePath, err)
	}
	return renamedImages, nil
}

// isRenamedImagesFile tells a renamed-images file (a YAML sequence of rules)
// from a skopeo YAML file (a mapping of registries) by the document's shape.
func isRenamedImagesFile(filePath string) (bool, error) {
	b, err := os.ReadFile(filepath.Clean(filePath))
	if err != nil {
		return false, fmt.Errorf("error reading %q: %w", filePath, err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(b, &document); err != nil {
		return false, fmt.Errorf("error parsing %q: %w", filePath, err)
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 {
		return false, fmt.Errorf("%q does not hold one YAML document", filePath)
	}
	switch document.Content[0].Kind {
	case yaml.SequenceNode:
		return true, nil
	case yaml.MappingNode:
		return false, nil
	default:
		return false, fmt.Errorf("%q is neither a renamed-images file nor a skopeo YAML file", filePath)
	}
}

// recordPath is where this run records the tags it copied. Every executor of a
// file owns a disjoint share of its rules (executorOwns) and writes its own
// record, so the executors of one file do not overwrite each other's.
func recordPath() string {
	return fmt.Sprintf("%s.%d%s", flagFile, flagExecutorID, recordFileSuffix)
}

// commandRun is invoked when `retagger run` is called.
func commandRun() {
	validateExecutorFlags()

	if err := os.MkdirAll(temporaryWorkingDir, 0750); err != nil {
		logrus.Fatal(err)
	}

	logger := logrus.WithField("executor", flagExecutorID)

	logger.Infof("Using file %q", flagFile)

	// Truncated up front, so the file exists for the mirror job to read even when
	// this run copies nothing.
	record, err := os.OpenFile(recordPath(), os.O_TRUNC|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		logger.Fatalf("error creating %q: %v", recordPath(), err)
	}
	defer func() {
		if err := record.Close(); err != nil {
			logger.Errorf("error closing %q: %v", recordPath(), err)
		}
	}()
	// commandRun copies one tag at a time, so this needs no locking.
	recordCopy = func(digest, image string) {
		if _, err := fmt.Fprintf(record, "%s %s%s\n", digest, dockerTransport, image); err != nil {
			logger.Errorf("error recording the copy of %q: %v", image, err)
		}
	}

	renamedImages, err := loadRenamedImages(flagFile)
	if err != nil {
		logger.Fatal(err)
	}
	logger.Infof("Found %d images to rename and copy", len(renamedImages))

	var tagSigner *signer
	if flagSign {
		if tagSigner, err = newSigner(logger); err != nil {
			logger.Fatal(err)
		}
	}

	// Iterate over every image x tag and retag/rebuild it
	errorCounter := 0
	for i, image := range renamedImages {
		if !executorOwns(i) {
			continue
		}
		if err := image.Validate(); err != nil {
			logger.Errorf("[%d/%d] %q error: %s", i+1, len(renamedImages), image.Image, err)
			errorCounter++
			continue
		}
		logger.Printf("[%d/%d] Retagging %q", i+1, len(renamedImages), image.Image)
		if image.SHA != "" {
			image.RetagUsingSHA(tagSigner)
		} else if err := image.RetagUsingTags(tagSigner); err != nil {
			logger.Errorf("got error: %v", err)
			errorCounter++
		}
	}

	if tagSigner != nil {
		logger.Info(tagSigner.Summary())
		errorCounter += tagSigner.Failed()
	}
	if errorCounter > 0 {
		logger.Fatalf("Retagging ended with %d errors", errorCounter)
	}
	logger.Infof("Done retagging %d images with no errors", len(renamedImages))
}

// skopeoSyncTags lists the image tags a skopeo YAML file governs, resolved
// against the source registry the way `skopeo sync` will: it runs
// `skopeo sync --dry-run` and reads the images and tags it would copy. The
// result maps the image name, without the registry, to its tags.
func skopeoSyncTags(filePath string) (map[string][]string, error) {
	c, _, stderr := command("skopeo", "sync", "--all", "--dry-run", "--src", "yaml", "--dest", "docker", filePath, "dry-run.invalid")
	if err := c.Run(); err != nil {
		return nil, fmt.Errorf("error running 'skopeo sync --dry-run': %w\n%s", err, stderr.String())
	}
	return parseSkopeoSyncOutput(stderr.String()), nil
}

// parseSkopeoSyncOutput reads the images and tags `skopeo sync --dry-run` reports.
func parseSkopeoSyncOutput(output string) map[string][]string {
	tagsPerImage := map[string][]string{}
	for _, m := range skopeoSyncOutputPattern.FindAllStringSubmatch(output, -1) {
		// by index: 0 - entire line, 1 - image name, 2 - tag
		tagsPerImage[m[1]] = append(tagsPerImage[m[1]], m[2])
	}
	return tagsPerImage
}

// commandFilter is invoked when `retagger filter` is called.
//
// The function reads a skopeo configuration file and runs `skopeo sync --dry-run`
// with it. The output is processed for image tags to be synced. Each tag checked
// against AzureCR and Aliyun. If a tag is missing in any of the registries,
// it is added to the list of tags to be synced. The list is stored in a file next
// to the input file, with the name suffixed with `.filtered`.
func commandFilter(filePath string) {
	if filePath == "" {
		logrus.Fatal("You need to specify filepath: 'retagger filter <path>'")
	}
	logStdOut.WithField("file", filePath)
	logStdErr.WithField("file", filePath)

	logStdOut.Infof("Listing images & tags")
	missingTagsPerImage := map[string][]string{}
	{
		tagsPerImage, err := skopeoSyncTags(filePath)
		if err != nil {
			logStdErr.Fatal(err)
		}
		if len(tagsPerImage) == 0 {
			logStdErr.Fatalf("found no images or tags in 'skopeo sync' output")
		}

		logStdOut.Infof("Found %d images, checking how many tags are missing", len(tagsPerImage))
		missingTagCount := 0
		for image, tags := range tagsPerImage {
			logStdOut.WithField("image", image).Debugf("searching for missing tags")
			azureTags, err := listTags(fmt.Sprintf("%s/%s", azureURL, imageBaseName(image)))
			if err != nil {
				logStdErr.WithField("image", image).Errorf("error listing AzureCR tags: %v", err)
				continue
			}
			aliyunTags, err := listTags(fmt.Sprintf("%s/%s", aliyunURL, imageBaseName(image)))
			if err != nil {
				logStdErr.WithField("image", image).Errorf("error listing Aliyun tags: %v", err)
				continue
			}
			/*
				Context: https://github.com/giantswarm/giantswarm/issues/31283

				I am not sure what to think about the above code. The comment to the `commandFilter`
				function states: `If a tag is missing in any of the registries, it is added to the
				list of tags to be synced.`, what means in order to proceed with a given image we need
				to establish the truth of:

				ImgTagsMissingIn(Azure) ∨ ImgTagsMissingIn(Aliyun) ≡ T

				In case any of the disjuncts is undefined, when error is returned, then obviously the
				predicate is undefined and the image is skipped, so the code meets specification.

				On the other hand, maybe the undefined state could be treated as false, what would change
				the postcondition to:

				ImgTagsMissingIn(Azure) = T ∨ ImgTagsMissingIn(Aliyun) = T ≡ T

				The question of whether that's possible or not boils down to the question: does it pose
				any danger to include an image if we do not know its state in the final registry? The
				repository for it may not exist at all in the registry, it may be already present there,
				with all the tags, or registry may not be accessible at all at the moment, etc.

				Maybe there is no danger to it, what's implied by how the retagger gets executed. Assuming
				tags are missing in one of the three registries, the retagger is anyway executed against
				all three of them in the CircleCI, meaning it must have a way, which is the `skopeo`,
				I believe, to account for tags already present in the destination registry. If so, the state
				of registries, that already have tags in question, do not really matter. Tags state should
				get correctly handled by the `skopeo` later, and in case there is a problem with the registry
				or repository, we should get an error.

				On the other hand, it wouldn't make any difference for the original issue, linked on top, for
				in its case the repository was missing in all three registries, so the result would still be
				the same.
			*/
			i := &RenamedImage{}
			missingTags := i.FindMissingTags(tags, azureTags, aliyunTags)
			missingTagCount += len(missingTags)
			missingTagsPerImage[image] = missingTags
		}
		logStdOut.Infof("Found %d missing tags", missingTagCount)
	}

	logStdOut.Debugf("Saving filtered file")
	filteredFile := skopeoFile{}
	{
		filePath = filepath.Clean(filePath)
		b, err := os.ReadFile(filePath)
		if err != nil {
			logStdErr.Fatalf("error reading file: %v", err)
		}
		if err := yaml.Unmarshal(b, &filteredFile); err != nil {
			logStdErr.Fatalf("error unmarshaling file: %v", err)
		}

		// Files are split by registry, so there is exactly one registry
		// defined in each one of them.
		registryName := maps.Keys(filteredFile)[0]
		// Ensure empty images map.
		filteredFile[registryName] = skopeoFileRegistry{
			Images: make(map[string][]string),
		}
		for fullImageName, tags := range missingTagsPerImage {
			if len(tags) > 0 {
				strippedImageName := strings.TrimPrefix(fullImageName, registryName)
				strippedImageName = strings.TrimLeft(strippedImageName, "/")
				filteredFile[registryName].Images[strippedImageName] = tags
			}
		}
	}

	b, err := yaml.Marshal(&filteredFile)
	if err != nil {
		logStdErr.Fatalf("error marshaling file: %v", err)
	}
	err = os.WriteFile(filePath+filteredFileSuffix, b, 0600)
	if err != nil {
		logStdErr.Fatalf("error writing file: %v", err)
	}
	logStdOut.Infof("Saved filtered file with missing tags")
}

func main() {
	if len(flag.Args()) == 0 {
		fmt.Println("retagger run             Retag images\nretagger filter <path>   Filter missing tags for skopeo YAML file\nretagger sign <path>     Sign the images a skopeo or renamed-images YAML file governs at the destination registry\nretagger verify-copied <filtered> <copied>   Fail when a tag the filtered file asks for has no line in the skopeo digestfile")
		fmt.Println("")
		flag.Usage()
		os.Exit(0)
	}

	switch flag.Arg(0) {
	case "run":
		commandRun()
	case "filter":
		commandFilter(flag.Arg(1))
	case "sign":
		commandSign(flag.Arg(1))
	case "verify-copied":
		commandVerifyCopied(flag.Arg(1), flag.Arg(2))
	default:
		logrus.Fatalf("unknown command: %v", flag.Args())
	}
}
