// Package image provides a tiny local image store. Each imported image is a
// read-only lower layer; container instances receive private overlayfs upper
// and work directories. Builds support only FROM, COPY, and RUN by design.
package image

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/TheronRadley/ctr/config"
	"golang.org/x/sys/unix"
)

const (
	DefaultStoreRoot     = "/var/lib/ctr/images"
	DefaultContainerRoot = "/var/lib/ctr/containers"
	maxArchiveBytes      = int64(16 << 30)
)

var imageNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// Manifest identifies the filesystem layers that make up a local image.
type Manifest struct {
	Name      string    `json:"name"`
	Layers    []string  `json:"layers"`
	CreatedAt time.Time `json:"created_at"`
}

// ContainerRoot describes the overlay mount prepared for one container.
type ContainerRoot struct {
	RootFS string `json:"rootfs"`
	Upper  string `json:"upper"`
	Work   string `json:"work"`
}

type instruction struct {
	op   string
	args string
}

// StoreRoot returns the image store path. CTR_IMAGE_DIR is useful for isolated
// test installations; production defaults to /var/lib/ctr/images.
func StoreRoot() string {
	root := os.Getenv("CTR_IMAGE_DIR")
	if root == "" {
		root = DefaultStoreRoot
	}
	return absoluteDirectory(root)
}

// ContainerStoreRoot returns the per-container overlay directory root.
func ContainerStoreRoot() string {
	root := os.Getenv("CTR_CONTAINER_DIR")
	if root == "" {
		root = DefaultContainerRoot
	}
	return absoluteDirectory(root)
}

func absoluteDirectory(root string) string {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return filepath.Clean(root)
	}
	return filepath.Clean(absolute)
}

// ValidateName rejects names that could escape the local image store.
func ValidateName(name string) error {
	if !imageNamePattern.MatchString(name) {
		return fmt.Errorf("invalid image name %q: use 1-128 letters, digits, '.', '_' or '-' and start with a letter or digit", name)
	}
	return nil
}

// Pull downloads a tar or tar.gz archive and extracts it into a new immutable
// image layer. The caller must be root only if the archive contains ownership
// or special file metadata; this extractor intentionally ignores ownership.
func Pull(ctx context.Context, name, sourceURL string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if strings.TrimSpace(sourceURL) == "" {
		return errors.New("image source URL is required")
	}
	store := StoreRoot()
	if err := os.MkdirAll(store, 0755); err != nil {
		return fmt.Errorf("create image store %q: %w", store, err)
	}
	finalDir := filepath.Join(store, name)
	if _, err := os.Lstat(finalDir); err == nil {
		return fmt.Errorf("image %q already exists", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect image path %q: %w", finalDir, err)
	}
	tempDir, err := os.MkdirTemp(store, ".pull-"+name+"-")
	if err != nil {
		return fmt.Errorf("create temporary image directory: %w", err)
	}
	defer os.RemoveAll(tempDir)
	layerDir := filepath.Join(tempDir, "layers", "rootfs")
	if err := os.MkdirAll(layerDir, 0755); err != nil {
		return fmt.Errorf("create image layer directory: %w", err)
	}

	log.Printf("download image %q from %s", name, sourceURL)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return fmt.Errorf("create image download request: %w", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("download image %q: %w", name, err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("download image %q: server returned %s", name, response.Status)
	}
	archivePath := filepath.Join(tempDir, "layer.tar")
	archive, err := os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create temporary archive: %w", err)
	}
	written, copyErr := io.Copy(archive, io.LimitReader(response.Body, maxArchiveBytes+1))
	closeErr := archive.Close()
	if copyErr != nil {
		return fmt.Errorf("save downloaded archive: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close downloaded archive: %w", closeErr)
	}
	if written > maxArchiveBytes {
		return fmt.Errorf("image archive exceeds the %d-byte safety limit", maxArchiveBytes)
	}
	if err := ExtractTar(ctx, archivePath, layerDir); err != nil {
		return fmt.Errorf("extract image layer: %w", err)
	}
	manifest := Manifest{Name: name, Layers: []string{"layers/rootfs"}, CreatedAt: time.Now().UTC()}
	if err := writeManifest(tempDir, manifest); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tempDir, finalDir); err != nil {
		return fmt.Errorf("install image %q: %w", name, err)
	}
	log.Printf("installed image %q at %s", name, finalDir)
	return nil
}

// Build parses a Dockerfile-like file and produces a flattened read-only layer.
// FROM is optional (or can be supplied with baseName); COPY and RUN are the
// only supported build instructions. RUN executes /bin/sh in a chroot of the
// temporary merged tree and is NOT a security boundary.
func Build(ctx context.Context, name, dockerfile, contextDir, baseName string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	content, err := os.ReadFile(dockerfile)
	if err != nil {
		return fmt.Errorf("read build file %q: %w", dockerfile, err)
	}
	parsedBase, instructions, err := parseBuildFile(string(content))
	if err != nil {
		return fmt.Errorf("parse build file %q: %w", dockerfile, err)
	}
	if baseName != "" && parsedBase != "" && baseName != parsedBase {
		return fmt.Errorf("--base %q conflicts with FROM %q", baseName, parsedBase)
	}
	if baseName == "" {
		baseName = parsedBase
	}
	contextRoot, err := filepath.Abs(contextDir)
	if err != nil {
		return fmt.Errorf("resolve build context %q: %w", contextDir, err)
	}
	contextRoot, err = filepath.EvalSymlinks(contextRoot)
	if err != nil {
		return fmt.Errorf("resolve build context symlinks %q: %w", contextDir, err)
	}
	contextInfo, err := os.Stat(contextRoot)
	if err != nil {
		return fmt.Errorf("inspect build context %q: %w", contextRoot, err)
	}
	if !contextInfo.IsDir() {
		return fmt.Errorf("build context %q is not a directory", contextRoot)
	}

	var lowerDirs []string
	if baseName != "" {
		if err := ValidateName(baseName); err != nil {
			return fmt.Errorf("base image: %w", err)
		}
		baseManifest, err := Load(baseName)
		if err != nil {
			return fmt.Errorf("load base image %q: %w", baseName, err)
		}
		lowerDirs, err = layerPaths(baseName, baseManifest)
		if err != nil {
			return err
		}
	}

	store := StoreRoot()
	if err := os.MkdirAll(store, 0755); err != nil {
		return fmt.Errorf("create image store %q: %w", store, err)
	}
	finalDir := filepath.Join(store, name)
	if _, err := os.Lstat(finalDir); err == nil {
		return fmt.Errorf("image %q already exists", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect image path %q: %w", finalDir, err)
	}
	tempDir, err := os.MkdirTemp(store, ".build-"+name+"-")
	if err != nil {
		return fmt.Errorf("create temporary build directory: %w", err)
	}
	defer os.RemoveAll(tempDir)
	if len(lowerDirs) == 0 {
		emptyLower := filepath.Join(tempDir, "empty-lower")
		if err := os.Mkdir(emptyLower, 0755); err != nil {
			return fmt.Errorf("create empty image lower layer: %w", err)
		}
		lowerDirs = []string{emptyLower}
	}
	upper := filepath.Join(tempDir, "upper")
	work := filepath.Join(tempDir, "work")
	merged := filepath.Join(tempDir, "merged")
	snapshot := filepath.Join(tempDir, "layers", "rootfs")
	for _, dir := range []string{upper, work, merged, snapshot} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("create build directory %q: %w", dir, err)
		}
	}
	if err := MountOverlay(ctx, lowerDirs, upper, work, merged); err != nil {
		return fmt.Errorf("mount build overlay: %w", err)
	}
	mounted := true
	defer func() {
		if mounted {
			if err := unix.Unmount(merged, unix.MNT_DETACH); err != nil {
				log.Printf("detach build overlay %s after failure: %v", merged, err)
			}
		}
	}()

	for _, item := range instructions {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch item.op {
		case "COPY":
			parts := strings.Fields(item.args)
			if len(parts) != 2 {
				return fmt.Errorf("COPY requires exactly a source and a destination: %q", item.args)
			}
			if err := copyFromContext(ctx, contextRoot, parts[0], merged, parts[1]); err != nil {
				return fmt.Errorf("COPY %s %s: %w", parts[0], parts[1], err)
			}
		case "RUN":
			if err := runBuildCommand(ctx, merged, item.args); err != nil {
				return fmt.Errorf("RUN %q: %w", item.args, err)
			}
		default:
			return fmt.Errorf("unsupported build instruction %q", item.op)
		}
	}
	if err := copyTree(ctx, merged, snapshot); err != nil {
		return fmt.Errorf("snapshot built image layer: %w", err)
	}
	if err := unix.Unmount(merged, unix.MNT_DETACH); err != nil {
		return fmt.Errorf("unmount build overlay %q: %w", merged, err)
	}
	mounted = false
	manifest := Manifest{Name: name, Layers: []string{"layers/rootfs"}, CreatedAt: time.Now().UTC()}
	if err := writeManifest(tempDir, manifest); err != nil {
		return err
	}
	// Keep only the immutable snapshot and manifest in the final image.
	for _, transient := range []string{"upper", "work", "merged", "empty-lower"} {
		if err := os.RemoveAll(filepath.Join(tempDir, transient)); err != nil {
			return fmt.Errorf("remove temporary build data %q: %w", transient, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tempDir, finalDir); err != nil {
		return fmt.Errorf("install image %q: %w", name, err)
	}
	log.Printf("built image %q at %s", name, finalDir)
	return nil
}

// Load reads and validates an image manifest from the local store.
func Load(name string) (Manifest, error) {
	if err := ValidateName(name); err != nil {
		return Manifest{}, err
	}
	dir := filepath.Join(StoreRoot(), name)
	file, err := os.Open(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return Manifest{}, fmt.Errorf("open image manifest for %q: %w", name, err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, fmt.Errorf("decode image manifest for %q: %w", name, err)
	}
	if manifest.Name != name || len(manifest.Layers) == 0 {
		return Manifest{}, fmt.Errorf("image %q has an invalid manifest", name)
	}
	if _, err := layerPaths(name, manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// MountContainerRoot creates a writable overlay rootfs for one container.
// Its upper and work directories are private to that container; lower layers
// remain read-only. The returned rootfs path is suitable for ctr create.
func MountContainerRoot(ctx context.Context, containerID, imageName string) (ContainerRoot, error) {
	if err := config.ValidateID(containerID); err != nil {
		return ContainerRoot{}, err
	}
	manifest, err := Load(imageName)
	if err != nil {
		return ContainerRoot{}, err
	}
	layers, err := layerPaths(imageName, manifest)
	if err != nil {
		return ContainerRoot{}, err
	}
	base := filepath.Join(ContainerStoreRoot(), containerID)
	root := ContainerRoot{
		RootFS: filepath.Join(base, "rootfs"),
		Upper:  filepath.Join(base, "upper"),
		Work:   filepath.Join(base, "work"),
	}
	if err := os.MkdirAll(filepath.Dir(base), 0755); err != nil {
		return ContainerRoot{}, fmt.Errorf("create container overlay parent %q: %w", filepath.Dir(base), err)
	}
	if err := os.Mkdir(base, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ContainerRoot{}, fmt.Errorf("container overlay directory %q already exists", base)
		}
		return ContainerRoot{}, fmt.Errorf("create container overlay directory %q: %w", base, err)
	}
	for _, dir := range []string{root.RootFS, root.Upper, root.Work} {
		if err := os.Mkdir(dir, 0700); err != nil {
			if cleanupErr := os.RemoveAll(base); cleanupErr != nil {
				log.Printf("remove incomplete overlay directory %s: %v", base, cleanupErr)
			}
			return ContainerRoot{}, fmt.Errorf("create container overlay directory %q: %w", dir, err)
		}
	}
	if err := MountOverlay(ctx, layers, root.Upper, root.Work, root.RootFS); err != nil {
		if cleanupErr := os.RemoveAll(base); cleanupErr != nil {
			log.Printf("remove failed overlay directory %s: %v", base, cleanupErr)
		}
		return ContainerRoot{}, err
	}
	return root, nil
}

// CleanupContainerRoot detaches and removes the per-container overlay storage.
func CleanupContainerRoot(ctx context.Context, containerID string, overlay ContainerRoot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := config.ValidateID(containerID); err != nil {
		return err
	}
	expected := filepath.Join(ContainerStoreRoot(), containerID)
	if filepath.Clean(overlay.RootFS) != filepath.Join(expected, "rootfs") {
		return fmt.Errorf("refusing to clean unexpected overlay path %q", overlay.RootFS)
	}
	log.Printf("unmount image overlay %s", overlay.RootFS)
	if err := unix.Unmount(overlay.RootFS, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("unmount image overlay %q: %w", overlay.RootFS, err)
	}
	if err := os.RemoveAll(expected); err != nil {
		return fmt.Errorf("remove container overlay data %q: %w", expected, err)
	}
	return nil
}

// MountOverlay mounts lowerDirs (read-only), upperDir (writable), and workDir
// at target using the kernel overlayfs. lowerDirs are ordered from highest to
// lowest precedence, as required by overlayfs's lowerdir option.
func MountOverlay(ctx context.Context, lowerDirs []string, upperDir, workDir, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(lowerDirs) == 0 {
		return errors.New("overlayfs requires at least one lower layer")
	}
	for _, dir := range append(append([]string{}, lowerDirs...), upperDir, workDir, target) {
		if strings.ContainsAny(dir, ":,") {
			return fmt.Errorf("overlay path %q contains ':' or ',' which cannot be represented safely in mount options", dir)
		}
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("inspect overlay directory %q: %w", dir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("overlay path %q is not a directory", dir)
		}
	}
	options := "lowerdir=" + strings.Join(lowerDirs, ":") + ",upperdir=" + upperDir + ",workdir=" + workDir
	log.Printf("mount overlayfs at %s with %d lower layer(s)", target, len(lowerDirs))
	if err := unix.Mount("overlay", target, "overlay", 0, options); err != nil {
		return fmt.Errorf("mount overlayfs at %q: %w", target, err)
	}
	return nil
}

// ExtractTar safely extracts a tar or gzip-compressed tar archive into an
// empty destination directory. Absolute archive names are treated as paths
// relative to the layer root; '..' traversal and writes through symlink
// parents are rejected.
func ExtractTar(ctx context.Context, archivePath, destination string) error {
	archive, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open archive %q: %w", archivePath, err)
	}
	defer archive.Close()
	info, err := archive.Stat()
	if err != nil {
		return fmt.Errorf("stat archive %q: %w", archivePath, err)
	}
	if info.Size() > maxArchiveBytes {
		return fmt.Errorf("archive exceeds the %d-byte safety limit", maxArchiveBytes)
	}
	if err := os.MkdirAll(destination, 0755); err != nil {
		return fmt.Errorf("create extraction directory %q: %w", destination, err)
	}
	root, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve extraction directory %q: %w", destination, err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve extraction directory symlinks %q: %w", destination, err)
	}

	var reader io.Reader = archive
	var gz *gzip.Reader
	var magic [2]byte
	if _, err := io.ReadFull(archive, magic[:]); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return fmt.Errorf("read archive header: %w", err)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind archive: %w", err)
	}
	if magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err = gzip.NewReader(archive)
		if err != nil {
			return fmt.Errorf("open gzip archive: %w", err)
		}
		defer gz.Close()
		reader = gz
	}

	tarReader := tar.NewReader(reader)
	var expandedBytes int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}
		if header.Size < 0 || header.Size > maxArchiveBytes-expandedBytes {
			return fmt.Errorf("archive expanded contents exceed the %d-byte safety limit", maxArchiveBytes)
		}
		expandedBytes += header.Size
		name, err := safeArchivePath(header.Name)
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		target := filepath.Join(root, filepath.FromSlash(name))
		if err := ensureInside(root, target); err != nil {
			return fmt.Errorf("archive entry %q: %w", header.Name, err)
		}
		if err := ensureNoSymlinkParents(root, target); err != nil {
			return fmt.Errorf("archive entry %q: %w", header.Name, err)
		}
		if existing, statErr := os.Lstat(target); statErr == nil && existing.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %q would overwrite a symlink", header.Name)
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("inspect archive target %q: %w", header.Name, statErr)
		}
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, safeMode(os.FileMode(header.Mode), true)); err != nil {
				return fmt.Errorf("create directory %q: %w", header.Name, err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return fmt.Errorf("create parent of %q: %w", header.Name, err)
			}
			file, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, safeMode(os.FileMode(header.Mode), false))
			if err != nil {
				return fmt.Errorf("create file %q: %w", header.Name, err)
			}
			_, copyErr := io.Copy(file, tarReader)
			closeErr := file.Close()
			if copyErr != nil {
				return fmt.Errorf("write file %q: %w", header.Name, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close file %q: %w", header.Name, closeErr)
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				return fmt.Errorf("create parent of symlink %q: %w", header.Name, err)
			}
			if err := os.Symlink(header.Linkname, target); err != nil {
				return fmt.Errorf("create symlink %q: %w", header.Name, err)
			}
		case tar.TypeLink:
			linkName, err := safeArchivePath(header.Linkname)
			if err != nil {
				return fmt.Errorf("hard link %q: %w", header.Name, err)
			}
			linkTarget := filepath.Join(root, filepath.FromSlash(linkName))
			if err := ensureInside(root, linkTarget); err != nil {
				return fmt.Errorf("hard link %q: %w", header.Name, err)
			}
			if err := ensureNoSymlinkParents(root, linkTarget); err != nil {
				return fmt.Errorf("hard link %q: %w", header.Name, err)
			}
			if err := os.Link(linkTarget, target); err != nil {
				return fmt.Errorf("create hard link %q: %w", header.Name, err)
			}
		default:
			return fmt.Errorf("archive entry %q has unsupported special type %d", header.Name, header.Typeflag)
		}
	}
	return nil
}

// parseBuildFile is pure parsing logic, exposed to package tests through the
// unexported instruction representation.
func parseBuildFile(content string) (string, []instruction, error) {
	var base string
	var instructions []instruction
	for lineNumber, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		op := strings.ToUpper(fields[0])
		rest := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
		switch op {
		case "FROM":
			if base != "" || rest == "" || len(instructions) != 0 {
				return "", nil, fmt.Errorf("line %d: FROM must appear once before other instructions", lineNumber+1)
			}
			base = rest
		case "COPY":
			if len(strings.Fields(rest)) != 2 {
				return "", nil, fmt.Errorf("line %d: COPY requires source and destination", lineNumber+1)
			}
			instructions = append(instructions, instruction{op: op, args: rest})
		case "RUN":
			if rest == "" {
				return "", nil, fmt.Errorf("line %d: RUN command is empty", lineNumber+1)
			}
			instructions = append(instructions, instruction{op: op, args: rest})
		default:
			return "", nil, fmt.Errorf("line %d: unsupported instruction %q (only FROM, COPY, and RUN are supported)", lineNumber+1, op)
		}
	}
	return base, instructions, nil
}

func runBuildCommand(ctx context.Context, rootfs, command string) error {
	log.Printf("run image build command in chroot: %s", command)
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/root"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: rootfs, Pdeathsig: syscall.SIGKILL}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("execute build command: %w", err)
	}
	return nil
}

func copyFromContext(ctx context.Context, contextRoot, source, destinationRoot, destination string) error {
	source = filepath.Clean(filepath.FromSlash(source))
	if filepath.IsAbs(source) || source == ".." || strings.HasPrefix(source, ".."+string(filepath.Separator)) {
		return fmt.Errorf("source %q escapes the build context", source)
	}
	sourcePath := filepath.Join(contextRoot, source)
	if err := ensureInside(contextRoot, sourcePath); err != nil {
		return err
	}
	if source != "." {
		resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(sourcePath))
		if err != nil {
			return fmt.Errorf("resolve source parent: %w", err)
		}
		if err := ensureInside(contextRoot, resolvedParent); err != nil {
			return fmt.Errorf("source parent escapes the build context: %w", err)
		}
		sourcePath = filepath.Join(resolvedParent, filepath.Base(sourcePath))
	}
	info, err := os.Lstat(sourcePath)
	if err != nil {
		return err
	}
	destinationPath, err := rootTarget(destinationRoot, destination)
	if err != nil {
		return err
	}
	if strings.HasSuffix(destination, "/") || strings.HasSuffix(destination, string(filepath.Separator)) {
		destinationPath = filepath.Join(destinationPath, filepath.Base(sourcePath))
	}
	if err := ensureSafeDestination(destinationRoot, destinationPath); err != nil {
		return err
	}
	if info.IsDir() {
		return copyTree(ctx, sourcePath, destinationPath)
	}
	return copyEntry(ctx, sourcePath, destinationPath, info)
}

func copyTree(ctx context.Context, source, destination string) error {
	return filepath.WalkDir(source, func(pathName string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(source, pathName)
		if err != nil {
			return err
		}
		target := destination
		if rel != "." {
			target = filepath.Join(destination, rel)
		}
		info, err := os.Lstat(pathName)
		if err != nil {
			return err
		}
		if err := ensureSafeDestination(destination, target); err != nil {
			return err
		}
		return copyEntry(ctx, pathName, target, info)
	})
}

func copyEntry(ctx context.Context, source, destination string, info os.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return fmt.Errorf("create destination parent: %w", err)
	}
	mode := safeMode(info.Mode().Perm(), info.IsDir())
	switch {
	case info.IsDir():
		if err := os.MkdirAll(destination, mode); err != nil {
			return err
		}
		return os.Chmod(destination, mode)
	case info.Mode()&os.ModeSymlink != 0:
		link, err := os.Readlink(source)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(destination); err != nil {
			return err
		}
		return os.Symlink(link, destination)
	case info.Mode().IsRegular():
		in, err := os.Open(source)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		return os.Chmod(destination, mode)
	default:
		return fmt.Errorf("unsupported file type at %q", source)
	}
}

func ensureSafeDestination(root, target string) error {
	if err := ensureInside(root, target); err != nil {
		return err
	}
	if err := ensureNoSymlinkParents(root, target); err != nil {
		return err
	}
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("destination %q is a symlink", target)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func rootTarget(root, target string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(target))
	if filepath.IsAbs(clean) {
		clean = strings.TrimLeft(clean, string(filepath.Separator))
	}
	if clean == "." || clean == "" {
		return root, nil
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("destination %q escapes the image root", target)
	}
	joined := filepath.Join(root, clean)
	if err := ensureInside(root, joined); err != nil {
		return "", err
	}
	return joined, nil
}

func safeArchivePath(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	name = strings.TrimLeft(name, "/")
	name = strings.TrimPrefix(name, "./")
	clean := path.Clean(name)
	if clean == "." || clean == "" {
		return ".", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("archive path %q escapes the layer root", name)
	}
	return clean, nil
}

func ensureInside(root, target string) error {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %q escapes %q", target, root)
	}
	return nil
}

func ensureNoSymlinkParents(root, target string) error {
	parent := filepath.Dir(target)
	for parent != root && parent != filepath.Dir(parent) {
		info, err := os.Lstat(parent)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path traverses symlink parent %q", parent)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent = filepath.Dir(parent)
	}
	return nil
}

func safeMode(mode os.FileMode, directory bool) os.FileMode {
	permissions := mode & 0777
	permissions &^= 06000
	if directory && permissions == 0 {
		permissions = 0755
	}
	if !directory && permissions == 0 {
		permissions = 0644
	}
	return permissions
}

func layerPaths(name string, manifest Manifest) ([]string, error) {
	base := filepath.Join(StoreRoot(), name)
	layers := make([]string, 0, len(manifest.Layers))
	for _, layer := range manifest.Layers {
		if filepath.IsAbs(layer) {
			return nil, fmt.Errorf("image %q has an absolute layer path %q", name, layer)
		}
		resolved := filepath.Clean(filepath.Join(base, layer))
		if err := ensureInside(base, resolved); err != nil {
			return nil, fmt.Errorf("image %q layer path: %w", name, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return nil, fmt.Errorf("inspect image layer %q: %w", resolved, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("image layer %q is not a directory", resolved)
		}
		layers = append(layers, resolved)
	}
	return layers, nil
}

func writeManifest(dir string, manifest Manifest) error {
	pathName := filepath.Join(dir, "manifest.json")
	file, err := os.OpenFile(pathName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("create image manifest %q: %w", pathName, err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	encodeErr := encoder.Encode(manifest)
	closeErr := file.Close()
	if encodeErr != nil {
		return fmt.Errorf("write image manifest: %w", encodeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close image manifest: %w", closeErr)
	}
	return nil
}
