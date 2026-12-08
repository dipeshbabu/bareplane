package upgradeplan

import (
	"errors"
	"strings"
	"testing"
)

func cluster(server string, kubelet string) Observed {
	return Observed{Server: "v" + server, Client: "v" + server, Nodes: []Node{
		{Name: "cp-2", ControlPlane: true, Ready: true, Kubelet: "v" + kubelet},
		{Name: "cp-1", ControlPlane: true, Ready: true, Kubelet: "v" + kubelet},
		{Name: "worker-1", Ready: true, Kubelet: "v" + kubelet},
	}}
}

func desired(target string) Desired {
	return Desired{Version: target, ControlPlanes: 2, Workers: 1, SupportedMinimum: "1.35.0", SupportedMaximum: "1.38.0"}
}

func refusalText(t *testing.T, err error) string {
	t.Helper()
	var refusal *Refusal
	if !errors.As(err, &refusal) || len(refusal.Reasons) == 0 {
		t.Fatalf("expected refusal, got %v", err)
	}
	return strings.Join(refusal.Reasons, "\n")
}

func TestDecideClassifiesSupportedChanges(t *testing.T) {
	for _, test := range []struct {
		current, target string
		kind            Kind
	}{
		{"1.36.4", "1.36.4", KindNone},
		{"1.36.2", "1.36.4", KindPatch},
		{"1.35.9", "1.36.0", KindMinor},
	} {
		plan, err := Decide(cluster(test.current, test.current), desired(test.target))
		if err != nil || plan.Kind != test.kind || plan.Current != test.current || plan.Target != test.target {
			t.Fatalf("%s -> %s: plan=%+v err=%v", test.current, test.target, plan, err)
		}
		if (test.kind == KindNone) != (len(plan.Steps) == 0) {
			t.Fatalf("%s -> %s: unexpected steps %v", test.current, test.target, plan.Steps)
		}
	}
}

func TestDecideOrdersControlPlanesBeforeWorkers(t *testing.T) {
	plan, err := Decide(cluster("1.35.9", "1.35.9"), desired("1.36.4"))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan.Steps, "\n")
	first := strings.Index(joined, "cp-1: upgrade kubeadm to v1.36.4, run 'kubeadm upgrade plan', then 'kubeadm upgrade apply v1.36.4'")
	second := strings.Index(joined, "cp-2: upgrade kubeadm to v1.36.4, run 'kubeadm upgrade node'")
	worker := strings.Index(joined, "worker-1: drain")
	if !strings.HasPrefix(plan.Steps[0], "take and verify an etcd snapshot") || first < 0 || second < first || worker < second ||
		!strings.Contains(plan.Steps[len(plan.Steps)-1], "full bootstrap health gate") {
		t.Fatalf("unexpected ordering:\n%s", joined)
	}
	if strings.Count(joined, "kubeadm upgrade apply") != 1 {
		t.Fatalf("only the first control plane may run upgrade apply:\n%s", joined)
	}
}

func TestDecideRefusesUnsafeChanges(t *testing.T) {
	notReady := cluster("1.36.4", "1.36.4")
	notReady.Nodes[2].Ready = false
	duplicate := cluster("1.36.4", "1.36.4")
	duplicate.Nodes[1].Name = "cp-2"
	oldClient := cluster("1.36.4", "1.36.4")
	oldClient.Client = "v1.34.0"
	noControlPlane := Observed{Server: "v1.36.4", Client: "v1.36.4", Nodes: []Node{{Name: "w", Ready: true, Kubelet: "v1.36.4"}}}

	for name, test := range map[string]struct {
		observed Observed
		desired  Desired
		want     string
	}{
		"downgrade":        {cluster("1.36.4", "1.36.4"), desired("1.36.2"), "downgrades are not supported"},
		"skipped minor":    {cluster("1.35.2", "1.35.2"), desired("1.37.1"), "upgrade through 1.36.x before 1.37.1"},
		"skewed kubelet":   {cluster("1.36.4", "1.36.2"), desired("1.36.4"), "skewed or mid-upgrade"},
		"not ready":        {notReady, desired("1.36.4"), "worker-1 is not Ready"},
		"duplicate name":   {duplicate, desired("1.36.4"), "duplicate node name"},
		"client skew":      {oldClient, desired("1.36.4"), "controller kubectl 1.34.0 is outside the supported skew"},
		"no control plane": {noControlPlane, desired("1.36.4"), "no control-plane nodes"},
		"topology":         {cluster("1.36.4", "1.36.4"), Desired{Version: "1.36.4", ControlPlanes: 3, Workers: 1, SupportedMinimum: "1.35.0", SupportedMaximum: "1.38.0"}, "reconcile topology"},
		"server range":     {cluster("1.34.9", "1.34.9"), desired("1.35.1"), "observed API server version 1.34.9 is outside"},
		"suffix":           {Observed{Server: "v1.36.4+k3s1", Client: "v1.36.4"}, desired("1.36.4"), "ambiguous or non-release"},
		"prerelease":       {cluster("1.36.4", "1.36.5-rc.0"), desired("1.36.4"), "ambiguous kubelet version"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Decide(test.observed, test.desired)
			if text := refusalText(t, err); !strings.Contains(text, test.want) {
				t.Fatalf("refusal %q does not mention %q", text, test.want)
			}
		})
	}
}

func TestParseVersionIsExact(t *testing.T) {
	for _, value := range []string{"1.36", "1.36.4.1", "01.36.4", "1.36.-1", "1.36.4 ", "", "vv1.36.4"} {
		if _, ok := parseVersion(value); ok {
			t.Fatalf("accepted %q", value)
		}
	}
	if v, ok := parseVersion("v1.36.10"); !ok || v.String() != "1.36.10" {
		t.Fatalf("parse v1.36.10 = %v %v", v, ok)
	}
}
