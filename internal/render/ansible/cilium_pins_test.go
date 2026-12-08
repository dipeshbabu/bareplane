package ansible

import (
	"reflect"
	"sort"
	"testing"

	"github.com/dipeshbabu/bareplane/internal/config"
	"gopkg.in/yaml.v3"
)

func TestReviewedCiliumVersionsMatchRolePins(t *testing.T) {
	data, err := bundleAssets.ReadFile("assets/roles/cilium/vars/main.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var vars struct {
		Pins map[string]string `yaml:"bareplane_cilium_sha256"`
	}
	if err := yaml.Unmarshal(data, &vars); err != nil {
		t.Fatal(err)
	}
	var pinned []string
	for version := range vars.Pins {
		pinned = append(pinned, version)
	}
	sort.Strings(pinned)
	if reviewed := config.ReviewedCiliumVersions(); !reflect.DeepEqual(pinned, reviewed) {
		t.Fatalf("Go reviewed Cilium versions %v differ from role pins %v", reviewed, pinned)
	}
}
