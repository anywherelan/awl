package awl

import (
	"archive/zip"
	"bytes"
	"embed"
	"fmt"
	"io"
	"io/fs"
)

//go:embed static
var frontendStatic embed.FS

func FrontendStatic() fs.FS {
	entries, err := frontendStatic.ReadDir("static")
	if err != nil {
		panic(err)
	}
	if len(entries) == 1 && entries[0].Name() == "static.zip" && !entries[0].IsDir() {
		file, err := frontendStatic.Open("static/static.zip")
		if err != nil {
			panic(err)
		}
		info, err := file.Stat()
		if err != nil {
			panic(err)
		}
		// Embedded files implement io.ReaderAt, so zip can read the archive in place.
		archive, err := zip.NewReader(file.(io.ReaderAt), info.Size())
		if err != nil {
			panic(fmt.Errorf("open embedded frontend archive: %w", err))
		}
		return zipFrontendFS{archive: archive}
	}

	fsys, err := fs.Sub(frontendStatic, "static")
	if err != nil {
		panic(err)
	}
	return fsys
}

type zipFrontendFS struct {
	archive *zip.Reader
}

func (z zipFrontendFS) Open(name string) (fs.File, error) {
	file, err := z.archive.Open(name)
	if err != nil {
		return nil, err
	}
	if _, isDir := file.(fs.ReadDirFile); isDir {
		return file, nil
	}
	return &zipFrontendFile{File: file, archive: z.archive, name: name}, nil
}

// Stream ordinary requests. Buffer the individual file only when http.FileServer
// needs to seek, for example to serve a byte range or rewind after MIME sniffing.
type zipFrontendFile struct {
	fs.File
	archive *zip.Reader
	name    string
	offset  int64
	content *bytes.Reader
}

func (f *zipFrontendFile) Read(p []byte) (int, error) {
	if f.content != nil {
		return f.content.Read(p)
	}
	n, err := f.File.Read(p)
	f.offset += int64(n)
	return n, err
}

func (f *zipFrontendFile) Seek(offset int64, whence int) (int64, error) {
	if f.content == nil {
		file, err := f.archive.Open(f.name)
		if err != nil {
			return 0, err
		}
		defer file.Close()

		data, err := io.ReadAll(file)
		if err != nil {
			return 0, err
		}
		f.content = bytes.NewReader(data)
		_, _ = f.content.Seek(f.offset, io.SeekStart)
	}
	return f.content.Seek(offset, whence)
}
