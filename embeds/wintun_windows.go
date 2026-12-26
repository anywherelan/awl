//go:build windows

package embeds

import (
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"golang.org/x/sys/windows"
)

//go:embed wintun.dll
var wintunDLL []byte

// Wintun 0.14.1. Update these hashes together with wintun_version in build.sh.
var wintunSHA256 = map[string]string{
	"386":   "d694fa46ab4cfebcb2632d094c7aa97278eef2f8052438621766d863ae98a931",
	"amd64": "e5da8447dc2c320edc0fc52fa01885c103de8c118481f683643cacc3220dafce",
	"arm64": "f7ba89005544be9d85231a9e0d5f23b2d15b3311667e2dad0debd344918a3f80",
}

var errWintunChecksum = errors.New("wintun.dll SHA-256 mismatch")

// PrepareWintun verifies the DLL next to the executable. Call release after
// initialization, once Wintun has loaded the DLL, or if initialization fails.
func PrepareWintun() (release func(), err error) {
	ex, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find executable for Wintun: %w", err)
	}
	path := filepath.Join(filepath.Dir(ex), "wintun.dll")
	file, err := prepareWintun(path, wintunDLL)
	if err != nil {
		return nil, fmt.Errorf("prepare %s: %w", path, err)
	}
	return func() { _ = file.Close() }, nil
}

func prepareWintun(path string, dll []byte) (*os.File, error) {
	want, ok := wintunSHA256[runtime.GOARCH]
	if !ok {
		return nil, fmt.Errorf("unsupported Wintun architecture %s", runtime.GOARCH)
	}
	if fmt.Sprintf("%x", sha256.Sum256(dll)) != want {
		return nil, fmt.Errorf("embedded resource for %s: %w", runtime.GOARCH, errWintunChecksum)
	}

	file, err := openVerifiedWintun(path, want, len(dll))
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, errWintunChecksum) {
		if err := installWintun(path, dll); err != nil {
			return nil, err
		}
		return openVerifiedWintun(path, want, len(dll))
	}
	return file, err
}

func openVerifiedWintun(path, wantSHA256 string, wantSize int) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, fmt.Errorf("encode DLL path: %w", err)
	}
	// The loader opens the DLL by name later. Allow other readers but deny
	// writes and replacement while we verify the file and initialize the TUN.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, fmt.Errorf("open DLL: %w", err)
	}
	file := os.NewFile(uintptr(handle), path)
	if err := verifyWintun(file, wantSHA256, wantSize); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func verifyWintun(file *os.File, wantSHA256 string, wantSize int) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
		return fmt.Errorf("read DLL attributes: %w", err)
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return errors.New("wintun.dll must be a regular file. Move awl to a new local folder outside OneDrive or other synced folders and try again")
	}
	if info.FileSizeHigh != 0 || int64(info.FileSizeLow) != int64(wantSize) {
		return errWintunChecksum
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return fmt.Errorf("read DLL: %w", err)
	}
	if fmt.Sprintf("%x", hash.Sum(nil)) != wantSHA256 {
		return errWintunChecksum
	}
	return nil
}

func installWintun(path string, dll []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "wintun-*.tmp")
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(dll)
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
