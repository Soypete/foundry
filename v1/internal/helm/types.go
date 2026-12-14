package helm

import (
	"slices"
	"time"
)

// Release represents a Helm release
type Release struct {
	Name       string
	Namespace  string
	Version    int
	Status     string
	Chart      string
	AppVersion string
	Updated    time.Time
}

// ReleaseState describes an installed release in enough detail to decide whether
// it can be upgraded. It names the values the release stores but never carries
// their contents, which may be credentials.
type ReleaseState struct {
	// Status is the newest revision's status (e.g. "deployed").
	Status string

	// Pending reports that an install, upgrade or rollback has not finished.
	Pending bool

	// ChartVersion is the chart version an upgrade would start from.
	ChartVersion string

	// SetValues holds the dotted paths (e.g. "operatorConfig.image.tag") of the
	// stored values an upgrade would start from. Null and empty values are left
	// out.
	SetValues []string

	// Resources are the objects in the manifest an upgrade would start from.
	Resources []ResourceRef
}

// HasValue reports whether the release stores a non-empty value at the dotted
// path. Only leaf paths match: "image.tag", not "image".
func (s ReleaseState) HasValue(path string) bool {
	return slices.Contains(s.SetValues, path)
}

// HasResource reports whether the release manifest contains the named object.
func (s ReleaseState) HasResource(kind, name string) bool {
	return slices.Contains(s.Resources, ResourceRef{Kind: kind, Name: name})
}

// ResourceRef identifies an object in a release manifest.
type ResourceRef struct {
	Kind string
	Name string
}

// Chart represents a Helm chart
type Chart struct {
	Name       string
	Version    string
	Repository string
}

// InstallOptions contains options for installing a Helm chart
type InstallOptions struct {
	ReleaseName     string
	Namespace       string
	Chart           string
	Version         string
	Values          map[string]interface{}
	CreateNamespace bool
	Wait            bool
	Timeout         time.Duration
}

// ValuesPolicy decides how an upgrade treats the values stored in the release.
type ValuesPolicy int

const (
	// ValuesHelmDefault is Helm's behavior without a flag: the given Values
	// replace the stored ones, except that empty Values keep them.
	ValuesHelmDefault ValuesPolicy = iota

	// ValuesReset discards the stored values, so anything absent from Values
	// falls back to the new chart's default even when Values is empty.
	ValuesReset

	// ValuesMerge layers Values over the stored values, on top of the new
	// chart's defaults (Helm's --reset-then-reuse-values). Helm's plain
	// --reuse-values is deliberately not offered: it renders the new templates
	// against the old chart's defaults, so any default the new chart introduced
	// is missing.
	ValuesMerge
)

// UpgradeOptions contains options for upgrading a Helm release
type UpgradeOptions struct {
	ReleaseName     string
	Namespace       string
	Chart           string
	Version         string
	Values          map[string]interface{}
	Install         bool // Install if not already installed
	CreateNamespace bool // Create namespace if it doesn't exist
	Wait            bool
	Timeout         time.Duration

	// ValuesPolicy decides what happens to the values the release already
	// carries. The zero value is Helm's own default.
	ValuesPolicy ValuesPolicy

	// DisableRetry runs the upgrade exactly once. Every attempt records a
	// release revision, and a Wait that times out is otherwise classified as a
	// transient error and retried.
	DisableRetry bool
}

// UninstallOptions contains options for uninstalling a Helm release
type UninstallOptions struct {
	ReleaseName string
	Namespace   string
	Wait        bool
	Timeout     time.Duration
}

// RepoAddOptions contains options for adding a Helm repository
type RepoAddOptions struct {
	Name        string
	URL         string
	Username    string
	Password    string
	ForceUpdate bool
}
