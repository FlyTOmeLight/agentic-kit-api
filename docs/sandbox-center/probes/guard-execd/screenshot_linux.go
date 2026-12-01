//go:build linux

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

const maxScreenshotSize = 20 << 20

const screenshotGroup = 65534

var browserDirectory = regexp.MustCompile(`^/tmp/browser-gen-[1-9][0-9]*$`)

// The browser UID opens the source and passes its FD to Guard. Guard validates
// that stream and publishes it in a root-owned directory.
func storeScreenshot(ctx context.Context, dir, workspace, operationID string) (*browserpolicy.Artifact, error) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(pair[0])
	sender := os.NewFile(uintptr(pair[1]), "screenshot-fd")
	cmd := guardHelper(ctx, browserUID, "browser-open-shot", dir, operationID)
	cmd.ExtraFiles = []*os.File{sender}
	err = cmd.Run()
	_ = sender.Close()
	if err != nil {
		return nil, err
	}
	file, err := receiveScreenshotFD(pair[0])
	if err != nil {
		return nil, err
	}
	defer file.Close()
	validated, size, err := screenshotStream(file)
	if err != nil {
		return nil, err
	}
	authority, err := openScreenshotMount()
	if err != nil {
		return nil, err
	}
	defer unix.Close(authority)
	name := "screenshot-" + operationID + ".png"
	hash := sha256.New()
	if err := writeScreenshot(authority, name, io.TeeReader(validated, hash), size); err != nil {
		return nil, err
	}
	relative := filepath.Join(filepath.Base(browserpolicy.ScreenshotDir), name)
	artifact := &browserpolicy.Artifact{
		Path:         filepath.Join(browserpolicy.ScreenshotDir, name),
		RelativePath: relative,
		SizeBytes:    size,
		SHA256:       hex.EncodeToString(hash.Sum(nil)),
	}
	if workspace != "/workspace" && copyDisplayScreenshot(workspace, authority, name, size) == nil {
		artifact.DisplayPath = filepath.Join(workspace, relative)
	}
	return artifact, nil
}

func receiveScreenshotFD(socket int) (*os.File, error) {
	data := make([]byte, 1)
	control := make([]byte, unix.CmsgSpace(4))
	n, size, flags, _, err := unix.Recvmsg(socket, data, control, unix.MSG_CMSG_CLOEXEC)
	if err != nil || n != 1 || flags&unix.MSG_CTRUNC != 0 {
		return nil, errors.New("invalid screenshot descriptor message")
	}
	messages, err := unix.ParseSocketControlMessage(control[:size])
	if err != nil || len(messages) != 1 {
		return nil, errors.New("missing screenshot descriptor")
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil || len(fds) != 1 {
		return nil, errors.New("invalid screenshot descriptor")
	}
	return os.NewFile(uintptr(fds[0]), "screenshot"), nil
}

func screenshotStream(file *os.File) (io.Reader, int64, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, 0, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return nil, 0, err
	}
	signature := []byte("\x89PNG\r\n\x1a\n")
	if !info.Mode().IsRegular() || stat.Uid != browserUID || info.Size() < int64(len(signature)) ||
		info.Size() > maxScreenshotSize {
		return nil, 0, errors.New("invalid screenshot ownership, file type or size")
	}
	got := make([]byte, len(signature))
	if _, err := io.ReadFull(file, got); err != nil || !bytes.Equal(got, signature) {
		return nil, 0, errors.New("invalid screenshot PNG signature")
	}
	return io.MultiReader(bytes.NewReader(got), file), info.Size(), nil
}

func browserHelper(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "browser-mkdir", "browser-remove", "browser-open-shot":
		if os.Geteuid() != browserUID || len(args) < 2 || !browserDirectory.MatchString(args[1]) {
			return true, errors.New("invalid browser directory helper")
		}
		dir := args[1]
		switch args[0] {
		case "browser-mkdir":
			return true, os.Mkdir(dir, 0o700)
		case "browser-remove":
			info, err := os.Lstat(dir)
			if errors.Is(err, os.ErrNotExist) {
				return true, nil
			}
			if err != nil {
				return true, err
			}
			if !info.IsDir() {
				return true, errors.New("invalid browser directory type")
			}
			return true, os.RemoveAll(dir)
		default:
			if len(args) != 3 || !operationIDPattern.MatchString(args[2]) {
				return true, errors.New("invalid screenshot operation")
			}
			return true, sendScreenshotFD(dir, args[2])
		}
	default:
		return false, nil
	}
}

const directoryFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func sendScreenshotFD(dir, operationID string) error {
	dirFD, err := unix.Open(dir, directoryFlags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dirFD)
	name := "shot-" + operationID + ".png"
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Unlinkat(dirFD, name, 0); err != nil {
		return err
	}
	return unix.Sendmsg(3, []byte{1}, unix.UnixRights(fd), nil, 0)
}

func openWorkspace(workspace string) (int, error) {
	if !browserpolicy.ValidWorkspace(workspace) {
		return -1, errors.New("invalid bound workspace")
	}
	fd, err := unix.Open("/workspace", directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	for _, segment := range strings.Split(strings.TrimPrefix(workspace, "/workspace"), "/") {
		if segment == "" {
			continue
		}
		next, err := unix.Openat(fd, segment, directoryFlags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

func openScreenshotMount() (int, error) {
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return -1, err
	}
	workspaceMounted, screenshotMounted := false, false
	for line := range strings.SplitSeq(string(info), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		switch fields[4] {
		case "/workspace":
			workspaceMounted = true
		case browserpolicy.ScreenshotDir:
			screenshotMounted = true
		}
	}
	if !workspaceMounted || !screenshotMounted {
		return -1, errors.New("workspace and screenshot directory must be separate mount points")
	}
	dir, err := unix.Open(browserpolicy.ScreenshotDir, directoryFlags, 0)
	if err != nil {
		return -1, err
	}
	if err := checkScreenshotDirectory(dir); err != nil {
		_ = unix.Close(dir)
		return -1, err
	}
	return dir, nil
}

func checkScreenshotDirectory(dir int) error {
	var stat unix.Stat_t
	if err := unix.Fstat(dir, &stat); err != nil {
		return err
	}
	if stat.Uid != 0 || stat.Mode&0o022 != 0 {
		return errors.New("unsafe screenshot directory ownership or permissions")
	}
	return nil
}

func copyDisplayScreenshot(workspace string, authority int, name string, size int64) error {
	fd, err := openWorkspace(workspace)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	subdir := filepath.Base(browserpolicy.ScreenshotDir)
	if err := unix.Mkdirat(fd, subdir, 0o750); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	dir, err := unix.Openat(fd, subdir, directoryFlags, 0)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	if err := checkScreenshotDirectory(dir); err != nil {
		return err
	}
	if err := unix.Fchown(dir, 0, screenshotGroup); err != nil {
		return err
	}
	if err := unix.Fchmod(dir, 0o750); err != nil {
		return err
	}
	canonical, err := unix.Openat(authority, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	source := os.NewFile(uintptr(canonical), name)
	defer source.Close()
	return writeScreenshot(dir, name, source, size)
}

func writeScreenshot(dir int, filename string, source io.Reader, size int64) error {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	name := ".shot-" + hex.EncodeToString(random[:])
	temp, err := unix.Openat(
		dir,
		name,
		unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0o640,
	)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(dir, name, 0)
	file := os.NewFile(uintptr(temp), name)
	defer file.Close()
	if err := file.Chown(0, screenshotGroup); err != nil {
		return err
	}
	if err := file.Chmod(0o640); err != nil {
		return err
	}
	if _, err := io.CopyN(file, source, size); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := unix.Renameat(dir, name, dir, filename); err != nil {
		return err
	}
	return unix.Fsync(dir)
}
