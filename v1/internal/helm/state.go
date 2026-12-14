package helm

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/releaseutil"
	"helm.sh/helm/v3/pkg/storage/driver"
	"sigs.k8s.io/yaml"
)

// ErrReleaseNotFound reports that no revision of a release exists.
var ErrReleaseNotFound = errors.New("release not found")

// ReleaseState reads the state of one release, whatever its status. Unlike List,
// it also finds releases that are pending or were uninstalled with their history
// kept.
//
// It returns ErrReleaseNotFound when the release has no revisions.
func (c *Client) ReleaseState(ctx context.Context, name, namespace string) (*ReleaseState, error) {
	if name == "" {
		return nil, fmt.Errorf("release name cannot be empty")
	}

	var state *ReleaseState
	err := retryTransient("release lookup", func() error {
		actionConfig, err := c.getActionConfig(c.namespaceOrDefault(namespace))
		if err != nil {
			return err
		}
		state, err = readReleaseState(actionConfig, name)
		return err
	})
	return state, err
}

// readReleaseState builds a ReleaseState from release storage.
func readReleaseState(actionConfig *action.Configuration, name string) (*ReleaseState, error) {
	last, err := actionConfig.Releases.Last(name)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, ErrReleaseNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read release %s: %w", name, err)
	}

	base, err := upgradeBase(actionConfig, last)
	if err != nil {
		return nil, fmt.Errorf("failed to read deployed revision of %s: %w", name, err)
	}
	resources, err := manifestResources(base.Manifest)
	if err != nil {
		return nil, fmt.Errorf("failed to parse the manifest of release %s", name)
	}

	state := &ReleaseState{
		Status:    last.Info.Status.String(),
		Pending:   last.Info.Status.IsPending(),
		SetValues: setValuePaths(base.Config),
		Resources: resources,
	}
	if base.Chart != nil && base.Chart.Metadata != nil {
		state.ChartVersion = base.Chart.Metadata.Version
	}
	return state, nil
}

// upgradeBase returns the revision Helm would upgrade from. That is the deployed
// one, which is not the newest when a later upgrade failed; its values and
// manifest are the ones that carry forward.
func upgradeBase(actionConfig *action.Configuration, last *release.Release) (*release.Release, error) {
	if last.Info.Status == release.StatusDeployed {
		return last, nil
	}
	deployed, err := actionConfig.Releases.Deployed(last.Name)
	if errors.Is(err, driver.ErrNoDeployedReleases) {
		return last, nil
	}
	return deployed, err
}

// setValuePaths returns the sorted dotted paths of the non-empty values.
func setValuePaths(values map[string]interface{}) []string {
	var paths []string
	for key, value := range values {
		switch v := value.(type) {
		case nil:
		case map[string]interface{}:
			for _, nested := range setValuePaths(v) {
				paths = append(paths, key+"."+nested)
			}
		case string:
			if v != "" {
				paths = append(paths, key)
			}
		default:
			paths = append(paths, key)
		}
	}
	sort.Strings(paths)
	return paths
}

// manifestResources lists the objects in a rendered manifest. Callers must not
// surface its error text, which can quote manifest contents.
func manifestResources(manifest string) ([]ResourceRef, error) {
	var refs []ResourceRef
	for _, doc := range releaseutil.SplitManifests(manifest) {
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
			return nil, err
		}
		if head.Kind != "" {
			refs = append(refs, ResourceRef{Kind: head.Kind, Name: head.Metadata.Name})
		}
	}
	return refs, nil
}
