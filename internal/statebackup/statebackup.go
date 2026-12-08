// Package statebackup archives, verifies and restores the private local state a
// Bareplane controller needs to keep operating a cluster: the configuration,
// Terraform state and the bootstrap ownership records (progress, SSH trust,
// private kubeconfig and receipts). Archives contain credentials and must be
// stored like the private key they accompany.
package statebackup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/dipeshbabu/bareplane/internal/config"
	"github.com/dipeshbabu/bareplane/internal/project"
)

const (
	ManifestName      = "MANIFEST.json"
	ReceiptName       = "backup-receipt.json"
	maximumFileSize   = 512 << 20
	maximumTotalSize  = 1 << 30
	maximumEntries    = 20000
	maximumManifest   = 8 << 20
	archiveConfigPath = "config/"
	archiveStatePath  = "state/"
)

// Excluded state directories are regenerable, transient or separately backed
// up: operation locks, private phase logs, Ansible scratch space and etcd
// snapshots (which are large and handled by bootstrap etcd-snapshot).
var excludedDirectories = map[string]bool{
	"bootstrap/logs":           true,
	"bootstrap/ansible-local":  true,
	"bootstrap/etcd-snapshots": true,
}

// Entry describes one archived file.
type Entry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest is the first archive member and binds every other member.
type Manifest struct {
	Version int     `json:"version"`
	Cluster string  `json:"cluster"`
	Created string  `json:"created"`
	Config  string  `json:"config"`
	Digest  string  `json:"digest"`
	Files   []Entry `json:"files"`
}

// Receipt records the last backup taken from this controller.
type Receipt struct {
	Version int    `json:"version"`
	Cluster string `json:"cluster"`
	Created string `json:"created"`
	Archive string `json:"archive"`
	Digest  string `json:"digest"`
}

// Result describes a created archive.
type Result struct {
	Path     string
	Manifest Manifest
}

func loadConfig(configPath string) (config.Config, []byte, error) {
	info, err := os.Lstat(configPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return config.Config{}, nil, errors.New("configuration must be a bounded regular file")
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return config.Config{}, nil, fmt.Errorf("read configuration: %w", err)
	}
	cfg, err := config.Load(bytes.NewReader(data))
	if err != nil {
		return config.Config{}, nil, fmt.Errorf("load configuration: %w", err)
	}
	return cfg, data, nil
}

func stateRoot(configPath string) (string, error) {
	bootstrap, err := project.BootstrapStateDirFor(configPath)
	if err != nil {
		return "", err
	}
	return filepath.Dir(bootstrap), nil
}

// collect lists the backed-up state files relative to the state root. Links
// and special files are refused rather than followed or skipped silently.
func collect(root string) ([]string, error) {
	var files []string
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	err := filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return errors.New("cannot inspect private state")
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if relative == "." {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("private state must not contain links: %s", relative)
		}
		if entry.IsDir() {
			if excludedDirectories[relative] || path.Base(relative) == ".operation.lock" {
				return filepath.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("private state must contain only regular files: %s", relative)
		}
		if relative == ReceiptName {
			return nil
		}
		files = append(files, relative)
		if len(files) > maximumEntries {
			return errors.New("private state has too many files to archive safely")
		}
		return nil
	})
	sort.Strings(files)
	return files, err
}

func digestFile(file string) (Entry, error) {
	handle, err := os.Open(file)
	if err != nil {
		return Entry{}, err
	}
	defer handle.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(handle, maximumFileSize+1))
	if err != nil || size > maximumFileSize {
		return Entry{}, errors.New("a private state file is too large or unreadable")
	}
	return Entry{Size: size, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func treeDigest(cluster string, entries []Entry) string {
	hash := sha256.New()
	fmt.Fprintf(hash, "bareplane-state-backup-v1\x00%s\x00", cluster)
	for _, entry := range entries {
		fmt.Fprintf(hash, "%s\x00%d\x00%s\x00", entry.Path, entry.Size, entry.SHA256)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// inventory digests the current configuration and state without locking.
func inventory(configPath string) (config.Config, []Entry, string, error) {
	cfg, data, err := loadConfig(configPath)
	if err != nil {
		return config.Config{}, nil, "", err
	}
	root, err := stateRoot(configPath)
	if err != nil {
		return config.Config{}, nil, "", err
	}
	files, err := collect(root)
	if err != nil {
		return config.Config{}, nil, "", err
	}
	sum := sha256.Sum256(data)
	entries := []Entry{{Path: archiveConfigPath + filepath.Base(configPath), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}}
	var total int64 = int64(len(data))
	for _, file := range files {
		entry, err := digestFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			return config.Config{}, nil, "", err
		}
		entry.Path = archiveStatePath + file
		total += entry.Size
		if total > maximumTotalSize {
			return config.Config{}, nil, "", errors.New("private state is too large to archive safely")
		}
		entries = append(entries, entry)
	}
	return cfg, entries, treeDigest(cfg.Metadata.Name, entries), nil
}

// Create writes a new owner-only archive into outputDir while holding both the
// Terraform and bootstrap operation locks, so no workflow changes state midway.
func Create(configPath, outputDir string, now time.Time) (result Result, returnErr error) {
	absoluteConfig, err := filepath.Abs(configPath)
	if err != nil {
		return Result{}, err
	}
	output, err := filepath.Abs(outputDir)
	if err != nil {
		return Result{}, err
	}
	info, err := os.Stat(output)
	if err != nil || !info.IsDir() {
		return Result{}, errors.New("backup output must be an existing directory")
	}
	bareplaneRoot := filepath.Join(filepath.Dir(absoluteConfig), ".bareplane")
	if inside(output, bareplaneRoot) {
		return Result{}, errors.New("backup output must be outside the project's .bareplane directory")
	}
	if _, _, err := loadConfig(absoluteConfig); err != nil {
		return Result{}, err
	}
	bootstrapLock, err := project.AcquireBootstrapOperation(absoluteConfig, "state-backup")
	if err != nil {
		return Result{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, bootstrapLock.Release()) }()
	terraformLock, err := project.AcquireTerraformOperation(absoluteConfig, "state-backup")
	if err != nil {
		return Result{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, terraformLock.Release()) }()

	cfg, entries, digest, err := inventory(absoluteConfig)
	if err != nil {
		return Result{}, err
	}
	manifest := Manifest{Version: 1, Cluster: cfg.Metadata.Name, Created: now.UTC().Format(time.RFC3339),
		Config: filepath.Base(absoluteConfig), Digest: digest, Files: entries}
	name := fmt.Sprintf("bareplane-state-%s-%s.tar.gz", cfg.Metadata.Name, now.UTC().Format("20060102T150405Z"))
	target := filepath.Join(output, name)
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return Result{}, errors.New("a backup archive with this name already exists")
	}
	staging, err := os.CreateTemp(output, ".bareplane-state-*.partial")
	if err != nil {
		return Result{}, errors.New("cannot create a private staging archive")
	}
	stagingPath := staging.Name()
	defer os.Remove(stagingPath)
	if err := staging.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		staging.Close()
		return Result{}, err
	}
	root, err := stateRoot(absoluteConfig)
	if err != nil {
		staging.Close()
		return Result{}, err
	}
	if err := writeArchive(staging, manifest, absoluteConfig, root); err != nil {
		staging.Close()
		return Result{}, err
	}
	if err := staging.Sync(); err != nil {
		staging.Close()
		return Result{}, err
	}
	if err := staging.Close(); err != nil {
		return Result{}, err
	}
	if _, err := Verify(stagingPath); err != nil {
		return Result{}, fmt.Errorf("the written archive failed verification: %w", err)
	}
	if err := os.Link(stagingPath, target); err != nil {
		// Fall back to rename where hard links are unavailable; the existence
		// check above still prevents silently replacing an earlier archive.
		if err := os.Rename(stagingPath, target); err != nil {
			return Result{}, fmt.Errorf("publish backup archive: %w", err)
		}
	}
	receipt := Receipt{Version: 1, Cluster: manifest.Cluster, Created: manifest.Created, Archive: name, Digest: digest}
	if err := writeReceipt(root, receipt); err != nil {
		return Result{}, err
	}
	return Result{Path: target, Manifest: manifest}, nil
}

func inside(child, parent string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && (relative == "." || (!strings.HasPrefix(relative, ".."+string(filepath.Separator)) && relative != ".." && !filepath.IsAbs(relative)))
}

func writeArchive(out io.Writer, manifest Manifest, configPath, root string) error {
	compressed := gzip.NewWriter(out)
	archive := tar.NewWriter(compressed)
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := writeMember(archive, ManifestName, bytes.NewReader(encoded), int64(len(encoded))); err != nil {
		return err
	}
	for _, entry := range manifest.Files {
		source := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(entry.Path, archiveStatePath)))
		if strings.HasPrefix(entry.Path, archiveConfigPath) {
			source = configPath
		}
		file, err := os.Open(source)
		if err != nil {
			return fmt.Errorf("read %s: %w", entry.Path, err)
		}
		hash := sha256.New()
		err = writeMember(archive, entry.Path, io.TeeReader(file, hash), entry.Size)
		file.Close()
		if err != nil {
			return err
		}
		if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return fmt.Errorf("%s changed while it was archived", entry.Path)
		}
	}
	if err := archive.Close(); err != nil {
		return err
	}
	return compressed.Close()
}

func writeMember(archive *tar.Writer, name string, content io.Reader, size int64) error {
	header := &tar.Header{Name: name, Mode: 0o600, Size: size, Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
	if err := archive.WriteHeader(header); err != nil {
		return err
	}
	written, err := io.Copy(archive, io.LimitReader(content, size+1))
	if err != nil || written != size {
		return fmt.Errorf("%s changed size while it was archived", name)
	}
	return nil
}

func validMemberPath(name string) bool {
	if name == "" || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) || path.IsAbs(name) || path.Clean(name) != name {
		return false
	}
	if strings.HasPrefix(name, archiveConfigPath) {
		base := strings.TrimPrefix(name, archiveConfigPath)
		return base != "" && !strings.Contains(base, "/") && base != "." && base != ".."
	}
	if !strings.HasPrefix(name, archiveStatePath) {
		return false
	}
	for _, part := range strings.Split(strings.TrimPrefix(name, archiveStatePath), "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// Verify reads an archive end to end and checks every member against the
// manifest. It writes nothing.
func Verify(archivePath string) (Manifest, error) {
	var manifest Manifest
	err := walkArchive(archivePath, func(*tar.Header, io.Reader) error { return nil }, &manifest)
	return manifest, err
}

func walkArchive(archivePath string, visit func(*tar.Header, io.Reader) error, out *Manifest) error {
	info, err := os.Lstat(archivePath)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("backup archive must be a regular file")
	}
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	compressed, err := gzip.NewReader(file)
	if err != nil {
		return errors.New("backup archive is not a gzip stream")
	}
	defer compressed.Close()
	archive := tar.NewReader(compressed)
	header, err := archive.Next()
	if err != nil || header.Name != ManifestName || header.Typeflag != tar.TypeReg || header.Size > maximumManifest {
		return errors.New("backup archive must start with its manifest")
	}
	data, err := io.ReadAll(io.LimitReader(archive, maximumManifest+1))
	if err != nil {
		return errors.New("backup manifest is unreadable")
	}
	var manifest Manifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || manifest.Version != 1 || manifest.Cluster == "" || len(manifest.Files) == 0 {
		return errors.New("backup manifest is malformed")
	}
	expected := map[string]Entry{}
	var total int64
	for _, entry := range manifest.Files {
		if !validMemberPath(entry.Path) || entry.Size < 0 || entry.Size > maximumFileSize || len(entry.SHA256) != 64 {
			return fmt.Errorf("backup manifest has an unsafe entry %q", entry.Path)
		}
		if _, duplicate := expected[entry.Path]; duplicate {
			return errors.New("backup manifest has duplicate entries")
		}
		total += entry.Size
		expected[entry.Path] = entry
	}
	if total > maximumTotalSize || manifest.Files[0].Path != archiveConfigPath+manifest.Config ||
		treeDigest(manifest.Cluster, manifest.Files) != manifest.Digest {
		return errors.New("backup manifest digest or configuration entry does not match")
	}
	seen := 0
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("backup archive is truncated or corrupt")
		}
		entry, ok := expected[header.Name]
		if !ok || header.Typeflag != tar.TypeReg || header.Size != entry.Size {
			return fmt.Errorf("backup archive has an unexpected member %q", header.Name)
		}
		delete(expected, header.Name)
		hash := sha256.New()
		if err := visit(header, io.TeeReader(io.LimitReader(archive, entry.Size), hash)); err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, io.TeeReader(io.LimitReader(archive, entry.Size), hash)); err != nil {
			return errors.New("backup archive is truncated or corrupt")
		}
		if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
			return fmt.Errorf("backup member %s does not match its manifest digest", header.Name)
		}
		seen++
	}
	if len(expected) != 0 || seen != len(manifest.Files) {
		return errors.New("backup archive is missing members listed in its manifest")
	}
	if _, err := io.Copy(io.Discard, compressed); err != nil {
		return errors.New("backup archive has a corrupt trailer")
	}
	*out = manifest
	return nil
}

// Restore recreates the configuration and private state into a new or empty
// project directory. It never merges into or overwrites an existing project.
func Restore(archivePath, targetDir, approval string) (Manifest, string, error) {
	manifest, err := Verify(archivePath)
	if err != nil {
		return Manifest{}, "", err
	}
	if approval != manifest.Cluster {
		return Manifest{}, "", errors.New("restore approval must exactly match the archived cluster name")
	}
	target, err := filepath.Abs(targetDir)
	if err != nil {
		return Manifest{}, "", err
	}
	if info, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(target, 0o700); err != nil {
			return Manifest{}, "", fmt.Errorf("create restore directory: %w", err)
		}
	} else if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Manifest{}, "", errors.New("restore target must be a new or empty real directory")
	} else if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		return Manifest{}, "", errors.New("restore target must be empty; Bareplane never merges into an existing project")
	}
	stateDir := filepath.Join(target, ".bareplane", "state")
	err = walkArchive(archivePath, func(header *tar.Header, content io.Reader) error {
		destination := filepath.Join(target, filepath.Base(header.Name))
		if strings.HasPrefix(header.Name, archiveStatePath) {
			destination = filepath.Join(stateDir, filepath.FromSlash(strings.TrimPrefix(header.Name, archiveStatePath)))
		}
		if !inside(destination, target) {
			return errors.New("backup member escapes the restore directory")
		}
		for parent := filepath.Dir(destination); parent != target; parent = filepath.Dir(parent) {
			if err := os.MkdirAll(parent, 0o700); err != nil {
				return err
			}
		}
		file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("restore %s: %w", header.Name, err)
		}
		_, copyErr := io.Copy(file, content)
		closeErr := file.Close()
		return errors.Join(copyErr, closeErr)
	}, &manifest)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("restore stopped; remove the partial directory before retrying: %w", err)
	}
	if runtime.GOOS != "windows" {
		_ = filepath.WalkDir(filepath.Join(target, ".bareplane"), func(current string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(current, 0o700)
			}
			return nil
		})
	}
	return manifest, filepath.Join(target, manifest.Config), nil
}

func writeReceipt(root string, receipt Receipt) error {
	encoded, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return err
	}
	staging, err := os.CreateTemp(root, ".backup-receipt-*")
	if err != nil {
		return errors.New("cannot stage the backup receipt")
	}
	name := staging.Name()
	defer os.Remove(name)
	_, writeErr := staging.Write(append(encoded, '\n'))
	closeErr := staging.Close()
	if writeErr != nil || closeErr != nil {
		return errors.New("cannot write the backup receipt")
	}
	return os.Rename(name, filepath.Join(root, ReceiptName))
}

// Status reports the last backup receipt and whether current state still
// matches it. It is read-only and never prints file contents.
type Status struct {
	Present bool
	Current bool
	Receipt Receipt
}

func Inspect(configPath string) (Status, error) {
	root, err := stateRoot(configPath)
	if err != nil {
		return Status{}, err
	}
	data, err := os.ReadFile(filepath.Join(root, ReceiptName))
	if errors.Is(err, os.ErrNotExist) {
		return Status{}, nil
	}
	if err != nil || len(data) > 4096 {
		return Status{}, errors.New("backup receipt is unreadable")
	}
	var receipt Receipt
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil || receipt.Version != 1 {
		return Status{}, errors.New("backup receipt is malformed")
	}
	_, _, digest, err := inventory(configPath)
	if err != nil {
		return Status{}, err
	}
	return Status{Present: true, Current: digest == receipt.Digest, Receipt: receipt}, nil
}
