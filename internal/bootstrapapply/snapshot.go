package bootstrapapply

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/dipeshbabu/bareplane/internal/project"
)

// SnapshotDirectory holds private etcd snapshots inside bootstrap state.
const SnapshotDirectory = "etcd-snapshots"

var snapshotIDPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[a-f0-9]{8}$`)

// ValidSnapshotID reports whether value is a Bareplane etcd snapshot identifier.
func ValidSnapshotID(value string) bool { return snapshotIDPattern.MatchString(value) }

// NewSnapshotID returns a sortable UTC timestamp with a random suffix.
func NewSnapshotID(now time.Time) (string, error) {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", errors.New("cannot generate a snapshot identifier")
	}
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix), nil
}

// Snapshot is the non-secret metadata recorded beside a verified snapshot.
type Snapshot struct {
	Version         int         `json:"version"`
	ID              string      `json:"id"`
	Cluster         string      `json:"cluster"`
	Member          string      `json:"member"`
	Kubernetes      string      `json:"kubernetes"`
	EtcdImage       string      `json:"etcd_image"`
	CASHA256        string      `json:"ca_sha256"`
	SHA256          string      `json:"sha256"`
	Size            json.Number `json:"size"`
	Revision        json.Number `json:"revision"`
	TotalKeys       json.Number `json:"total_keys"`
	Hash            json.Number `json:"hash"`
	RestoreVerified bool        `json:"restore_verified"`
	Path            string      `json:"-"`
}

// PrepareSnapshot creates the private snapshot parent directory and refuses
// to reuse an identifier.
func PrepareSnapshot(configPath, id string) (string, error) {
	if !ValidSnapshotID(id) {
		return "", errors.New("invalid etcd snapshot identifier")
	}
	stateDir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return "", err
	}
	parent := filepath.Join(stateDir, SnapshotDirectory)
	if err := ensurePrivateDirectory(parent); err != nil {
		return "", err
	}
	target := filepath.Join(parent, id)
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("an etcd snapshot with this identifier already exists")
	}
	if err := os.Mkdir(target, 0o700); err != nil {
		return "", errors.New("cannot create the private etcd snapshot directory")
	}
	return target, nil
}

// VerifySnapshot checks the fetched snapshot against its recorded metadata,
// enforces owner-only permissions and returns the record.
func VerifySnapshot(configPath, cluster, id string) (Snapshot, error) {
	if !ValidSnapshotID(id) {
		return Snapshot{}, errors.New("invalid etcd snapshot identifier")
	}
	stateDir, err := project.InspectBootstrapState(configPath)
	if err != nil {
		return Snapshot{}, err
	}
	directory := filepath.Join(stateDir, SnapshotDirectory, id)
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Snapshot{}, errors.New("the etcd snapshot directory is missing or redirected")
	}
	metadata, err := readBoundedRegular(filepath.Join(directory, "snapshot.json"), 16384)
	if err != nil {
		return Snapshot{}, errors.New("the etcd snapshot metadata is missing or unsafe")
	}
	var record Snapshot
	decoder := json.NewDecoder(bytes.NewReader(metadata))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return Snapshot{}, errors.New("the etcd snapshot metadata is malformed")
	}
	if record.Version != 1 || record.ID != id || record.Cluster != cluster || !validDigest(record.SHA256) ||
		!validDigest(record.CASHA256) || !record.RestoreVerified {
		return Snapshot{}, errors.New("the etcd snapshot metadata does not match this verified snapshot")
	}
	for _, number := range []json.Number{record.Size, record.Revision, record.TotalKeys} {
		if value, err := number.Int64(); err != nil || value <= 0 {
			return Snapshot{}, errors.New("the etcd snapshot metadata has invalid counters")
		}
	}
	path := filepath.Join(directory, "snapshot.db")
	file, err := os.Open(path)
	if err != nil {
		return Snapshot{}, errors.New("the fetched etcd snapshot is missing")
	}
	defer file.Close()
	fileInfo, err := os.Lstat(path)
	if err != nil || !fileInfo.Mode().IsRegular() {
		return Snapshot{}, errors.New("the fetched etcd snapshot must be a regular file")
	}
	size, _ := record.Size.Int64()
	digest := sha256.New()
	written, err := io.Copy(digest, file)
	if err != nil || written != size || hex.EncodeToString(digest.Sum(nil)) != record.SHA256 {
		return Snapshot{}, errors.New("the fetched etcd snapshot does not match its recorded size and SHA-256")
	}
	for _, item := range []struct {
		path string
		mode os.FileMode
	}{{directory, 0o700}, {path, 0o600}, {filepath.Join(directory, "snapshot.json"), 0o600}} {
		if err := os.Chmod(item.path, item.mode); err != nil {
			return Snapshot{}, fmt.Errorf("restrict etcd snapshot permissions: %w", err)
		}
	}
	record.Path = path
	return record, nil
}

func readBoundedRegular(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("not a bounded regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("not a bounded regular file")
	}
	return data, nil
}
