//go:build windows

package embeds

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestPrepareWintun(t *testing.T) {
	require.NotEmpty(t, wintunDLL)
	corrupt := bytes.Clone(wintunDLL)
	corrupt[0] ^= 1
	for _, tc := range []struct {
		name string
		old  []byte
	}{
		{"missing", nil},
		{"truncated", wintunDLL[:len(wintunDLL)/2]},
		{"corrupt", corrupt},
		{"old", []byte("old DLL")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "wintun.dll")
			if tc.old != nil {
				require.NoError(t, os.WriteFile(path, tc.old, 0600))
			}
			file, err := prepareWintun(path, wintunDLL)
			require.NoError(t, err)

			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.True(t, bytes.Equal(wintunDLL, got))
			// The file returned after replacement must be the one we verified.
			require.ErrorIs(t, os.WriteFile(path, corrupt, 0600), windows.ERROR_SHARING_VIOLATION)
			require.Error(t, os.Remove(path))
			require.NoError(t, file.Close())
			require.NoError(t, os.Remove(path))
			entries, err := os.ReadDir(filepath.Dir(path))
			require.NoError(t, err)
			require.Empty(t, entries)
		})
	}
}

func TestPrepareWintunReusesVerifiedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wintun.dll")
	require.NoError(t, os.WriteFile(path, wintunDLL, 0600))
	first, err := prepareWintun(path, wintunDLL)
	require.NoError(t, err)

	// The first handle blocks any attempted rewrite, but another check works.
	second, err := prepareWintun(path, wintunDLL)
	require.NoError(t, err)
	require.NoError(t, second.Close())
	replacement := filepath.Join(dir, "replacement")
	require.NoError(t, os.WriteFile(replacement, []byte("replacement"), 0600))
	require.Error(t, os.Rename(replacement, path))
	require.NoError(t, first.Close())
	require.NoError(t, os.Rename(replacement, path))
	require.NoError(t, os.WriteFile(path, nil, 0600))
}

func TestPrepareWintunRejectsBadEmbed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wintun.dll")
	file, err := prepareWintun(path, []byte("wrong architecture"))
	require.ErrorIs(t, err, errWintunChecksum)
	require.Nil(t, file)
	require.NoFileExists(t, path)
}

func TestPrepareWintunRejectsDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wintun.dll")
	require.NoError(t, os.Mkdir(path, 0700))
	file, err := prepareWintun(path, wintunDLL)
	require.Error(t, err)
	require.Nil(t, file)
	require.DirExists(t, path)
}

func TestPrepareWintunRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	path := filepath.Join(dir, "wintun.dll")
	require.NoError(t, os.WriteFile(target, wintunDLL, 0600))
	if err := os.Symlink(target, path); errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		t.Skip(err)
	} else {
		require.NoError(t, err)
	}
	_, err := os.Readlink(path)
	require.NoError(t, err)
	file, err := prepareWintun(path, wintunDLL)
	require.ErrorContains(t, err, "Move awl to a new local folder")
	require.Nil(t, file)
	_, err = os.Readlink(path)
	require.NoError(t, err)
}

func TestVerifyWintunRejectsWrongSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wintun.dll")
	require.NoError(t, os.WriteFile(path, wintunDLL, 0600))
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	err = verifyWintun(file, wintunSHA256[runtime.GOARCH], len(wintunDLL)+1)
	require.ErrorIs(t, err, errWintunChecksum)
}

func TestVerifyWintunReadError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wintun.dll")
	require.NoError(t, os.WriteFile(path, wintunDLL, 0600))
	// A write-only handle allows inspecting the file but not hashing it.
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(t, err)
	defer file.Close()
	err = verifyWintun(file, wintunSHA256[runtime.GOARCH], len(wintunDLL))
	require.ErrorIs(t, err, windows.ERROR_ACCESS_DENIED)
}

func TestPrepareWintunBusyFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag int
	}{
		{"cannot open", os.O_RDWR},
		{"cannot replace", os.O_RDONLY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "wintun.dll")
			old := []byte("old DLL")
			require.NoError(t, os.WriteFile(path, old, 0600))
			busy, err := os.OpenFile(path, tc.flag, 0)
			require.NoError(t, err)
			defer busy.Close()
			file, err := prepareWintun(path, wintunDLL)
			require.Error(t, err)
			require.Nil(t, file)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, old, got)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
		})
	}
}
