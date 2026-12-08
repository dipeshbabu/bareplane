// Package gitopsplan compares a previously rendered GitOps export with the
// current renderer's output and decides whether the change is a supported
// upgrade or rollback. It performs no I/O.
package gitopsplan

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// crdComponents ship CustomResourceDefinitions. Kubernetes does not
// downgrade stored objects, and upstream supports moving these components
// one minor version at a time only.
var crdComponents = map[string]bool{"argocd": true, "cert-manager": true, "vault": true}

var imagePattern = regexp.MustCompile(`(?m)^\s*(?:-\s+)?image:\s*["']?([a-z0-9][a-z0-9./_-]*)(?::([A-Za-z0-9._-]+))?(?:@sha256:[a-f0-9]{64})?["']?\s*$`)
var versionPattern = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)`)

// VersionChange is one container image repository whose tag changed.
type VersionChange struct {
	Image string
	From  string
	To    string
	// Direction is "upgrade", "downgrade" or "change" when tags are not
	// comparable semantic versions.
	Direction string
}

// Component summarizes the changes under one component directory.
type Component struct {
	Name        string
	Added       []string
	Removed     []string
	Changed     []string
	CRDsChanged bool
	Versions    []VersionChange
}

// Plan is the ordered, reviewed difference between two exports.
type Plan struct {
	Components []Component
	Refusals   []string
	Warnings   []string
}

// Unchanged reports whether the exports are identical.
func (p Plan) Unchanged() bool { return len(p.Components) == 0 }

func componentOf(path string) string {
	parts := strings.SplitN(path, "/", 3)
	if len(parts) >= 2 && parts[0] == "components" {
		return parts[1]
	}
	if parts[0] == "bootstrap" {
		return "bootstrap"
	}
	return "repository"
}

func images(files map[string][]byte) map[string]string {
	found := map[string]string{}
	for _, content := range files {
		for _, match := range imagePattern.FindAllSubmatch(content, -1) {
			if len(match[2]) > 0 {
				found[string(match[1])] = string(match[2])
			}
		}
	}
	return found
}

func parse(tag string) ([3]int, bool) {
	match := versionPattern.FindStringSubmatch(tag)
	if match == nil {
		return [3]int{}, false
	}
	var version [3]int
	for i := range version {
		version[i], _ = strconv.Atoi(match[i+1])
	}
	return version, true
}

func compare(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func hasCRD(content []byte) bool {
	return bytes.Contains(content, []byte("kind: CustomResourceDefinition"))
}

// Diff compares the previous export with the next one. waves orders
// components; components missing from waves sort after known ones by name.
func Diff(previous, next map[string][]byte, waves map[string]int) Plan {
	grouped := map[string]*Component{}
	previousFiles, nextFiles := map[string]map[string][]byte{}, map[string]map[string][]byte{}
	get := func(name string) *Component {
		if grouped[name] == nil {
			grouped[name] = &Component{Name: name}
		}
		return grouped[name]
	}
	for path, content := range previous {
		name := componentOf(path)
		if previousFiles[name] == nil {
			previousFiles[name] = map[string][]byte{}
		}
		previousFiles[name][path] = content
		if updated, ok := next[path]; !ok {
			component := get(name)
			component.Removed = append(component.Removed, path)
			component.CRDsChanged = component.CRDsChanged || hasCRD(content)
		} else if !bytes.Equal(content, updated) {
			component := get(name)
			component.Changed = append(component.Changed, path)
			component.CRDsChanged = component.CRDsChanged || hasCRD(content) || hasCRD(updated)
		}
	}
	for path, content := range next {
		name := componentOf(path)
		if nextFiles[name] == nil {
			nextFiles[name] = map[string][]byte{}
		}
		nextFiles[name][path] = content
		if _, ok := previous[path]; !ok {
			component := get(name)
			component.Added = append(component.Added, path)
			component.CRDsChanged = component.CRDsChanged || hasCRD(content)
		}
	}

	plan := Plan{}
	for name, component := range grouped {
		sort.Strings(component.Added)
		sort.Strings(component.Removed)
		sort.Strings(component.Changed)
		before, after := images(previousFiles[name]), images(nextFiles[name])
		var repositories []string
		for repository := range before {
			if _, ok := after[repository]; ok && before[repository] != after[repository] {
				repositories = append(repositories, repository)
			}
		}
		sort.Strings(repositories)
		for _, repository := range repositories {
			change := VersionChange{Image: repository, From: before[repository], To: after[repository], Direction: "change"}
			from, fromOK := parse(change.From)
			to, toOK := parse(change.To)
			if fromOK && toOK {
				switch compare(from, to) {
				case -1:
					change.Direction = "upgrade"
				case 1:
					change.Direction = "downgrade"
				}
				if crdComponents[name] {
					switch {
					case change.Direction == "downgrade" && (from[0] != to[0] || from[1] != to[1]):
						plan.Refusals = append(plan.Refusals, fmt.Sprintf("%s: %s %s -> %s rolls back across a minor version; CRDs and stored objects are not downgraded", name, repository, change.From, change.To))
					case change.Direction == "upgrade" && (from[0] != to[0] || to[1] > from[1]+1):
						plan.Refusals = append(plan.Refusals, fmt.Sprintf("%s: %s %s -> %s skips a minor version; upgrade one minor at a time", name, repository, change.From, change.To))
					}
				}
				if change.Direction == "downgrade" && !crdComponents[name] {
					plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s: %s is rolled back %s -> %s; confirm the component's stored data supports it", name, repository, change.From, change.To))
				}
			} else if crdComponents[name] {
				plan.Refusals = append(plan.Refusals, fmt.Sprintf("%s: %s tag %s -> %s is not a comparable release version", name, repository, change.From, change.To))
			}
			component.Versions = append(component.Versions, change)
		}
		if len(component.Removed) > 0 && len(nextFiles[name]) == 0 && name != "repository" && name != "bootstrap" {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%s: the component is removed from Git; Bareplane disables cascading prune, so delete its live resources explicitly after review", name))
		}
		plan.Components = append(plan.Components, *component)
	}
	sort.Slice(plan.Components, func(i, j int) bool {
		a, b := plan.Components[i], plan.Components[j]
		// CRD-bearing changes first, then dependency waves, then name.
		if a.CRDsChanged != b.CRDsChanged {
			return a.CRDsChanged
		}
		waveA, knownA := waves[a.Name]
		waveB, knownB := waves[b.Name]
		if knownA != knownB {
			return knownA
		}
		if waveA != waveB {
			return waveA < waveB
		}
		return a.Name < b.Name
	})
	sort.Strings(plan.Refusals)
	sort.Strings(plan.Warnings)
	return plan
}
