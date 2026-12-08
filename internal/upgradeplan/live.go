package upgradeplan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// KubeconfigFilename is the private project credential written by bootstrap.
	KubeconfigFilename = "admin.conf"
	maximumKubeconfig  = 1 << 20
	maximumOutput      = 4 << 20
	commandTimeout     = 30 * time.Second
)

// LookPathFunc resolves an executable on the controller.
type LookPathFunc func(string) (string, error)

// RunFunc runs one read-only kubectl invocation and returns its bounded stdout.
type RunFunc func(ctx context.Context, binary string, args, env []string) ([]byte, error)

// Reader reads the live cluster view through kubectl.
type Reader struct {
	LookPath LookPathFunc
	Run      RunFunc
	Environ  func() []string
}

// CheckKubeconfig validates the private project credential without reading it.
func CheckKubeconfig(stateDir string) (string, error) {
	path := filepath.Join(stateDir, KubeconfigFilename)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("private project kubeconfig is missing; recover it with 'bareplane bootstrap recover-kubeconfig'")
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maximumKubeconfig {
		return "", errors.New("private project kubeconfig must be a bounded, non-empty regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("private project kubeconfig must have owner-only permissions")
	}
	return path, nil
}

// Read collects the API server, controller kubectl and node versions using
// only read verbs. The global kubeconfig and kubectl preferences are ignored.
func (r Reader) Read(ctx context.Context, kubeconfig string) (Observed, error) {
	lookPath, run, environ := r.LookPath, r.Run, r.Environ
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if run == nil {
		run = runBounded
	}
	if environ == nil {
		environ = os.Environ
	}
	binary, err := lookPath("kubectl")
	if err != nil {
		return Observed{}, errors.New("controller kubectl is unavailable")
	}
	cache, err := os.MkdirTemp("", "bareplane-upgrade-plan-")
	if err != nil {
		return Observed{}, errors.New("cannot create a private kubectl cache directory")
	}
	defer os.RemoveAll(cache)
	env := isolatedEnvironment(environ(), cache)
	common := []string{"--kubeconfig", kubeconfig, "--cache-dir", filepath.Join(cache, "kube"), "--request-timeout=20s"}

	versionOutput, err := run(ctx, binary, append(append([]string{}, common...), "version", "--output=json"), env)
	if err != nil {
		return Observed{}, errors.New("could not read Kubernetes versions through the private project kubeconfig")
	}
	var versions struct {
		Client struct {
			GitVersion string `json:"gitVersion"`
		} `json:"clientVersion"`
		Server *struct {
			GitVersion string `json:"gitVersion"`
		} `json:"serverVersion"`
	}
	if err := decodeSingle(versionOutput, &versions); err != nil || versions.Server == nil {
		return Observed{}, errors.New("the Kubernetes version response was malformed")
	}

	nodeOutput, err := run(ctx, binary, append(append([]string{}, common...), "get", "nodes", "--output=json"), env)
	if err != nil {
		return Observed{}, errors.New("could not list Kubernetes nodes through the private project kubeconfig")
	}
	var list struct {
		Kind  string `json:"kind"`
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				NodeInfo struct {
					KubeletVersion string `json:"kubeletVersion"`
				} `json:"nodeInfo"`
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(nodeOutput, &list); err != nil || list.Kind != "List" {
		return Observed{}, errors.New("the Kubernetes node response was malformed")
	}
	observed := Observed{Server: versions.Server.GitVersion, Client: versions.Client.GitVersion}
	for _, item := range list.Items {
		_, controlPlane := item.Metadata.Labels["node-role.kubernetes.io/control-plane"]
		node := Node{Name: item.Metadata.Name, ControlPlane: controlPlane, Kubelet: item.Status.NodeInfo.KubeletVersion}
		for _, condition := range item.Status.Conditions {
			if condition.Type == "Ready" {
				node.Ready = condition.Status == "True"
			}
		}
		observed.Nodes = append(observed.Nodes, node)
	}
	return observed, nil
}

// decodeSingle accepts kubectl's version document, which may carry extra
// fields such as kustomizeVersion, but requires exactly one JSON value.
func decodeSingle(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("trailing data")
	}
	return nil
}

func isolatedEnvironment(base []string, home string) []string {
	allowed := map[string]bool{"PATH": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "SYSTEMROOT": true, "TMPDIR": true, "TMP": true, "TEMP": true}
	env := make([]string, 0, len(allowed)+2)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if allowed[strings.ToUpper(key)] {
			env = append(env, entry)
		}
	}
	// A private HOME keeps ~/.kube/config, kuberc and plugins out of the read.
	return append(env, "HOME="+home, "KUBECTL_KUBERC=false")
}

type boundedBuffer struct {
	bytes.Buffer
	exceeded bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maximumOutput {
		b.exceeded = true
		return 0, errors.New("output limit exceeded")
	}
	return b.Buffer.Write(p)
}

func runBounded(ctx context.Context, binary string, args, env []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, binary, args...)
	command.Env = env
	command.Stdin = nil
	command.WaitDelay = time.Second
	var output boundedBuffer
	command.Stdout, command.Stderr = &output, io.Discard
	if err := command.Run(); err != nil || output.exceeded || ctx.Err() != nil {
		return nil, errors.New("kubectl read failed")
	}
	return output.Bytes(), nil
}
