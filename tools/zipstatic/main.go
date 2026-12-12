// Command zipstatic builds a reproducible ZIP of Flutter web assets.
// It visits files in lexical order and writes fixed timestamps and metadata,
// so the archive depends on the paths and contents of the included files.
package main

import (
	"archive/zip"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: zipstatic <web directory> <output zip>")
	}
	if err := writeArchive(os.DirFS(os.Args[1]), os.Args[2]); err != nil {
		log.Fatal(err)
	}
}

func writeArchive(src fs.FS, output string) (err error) {
	//nolint:gosec
	file, err := os.Create(output)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	archive := zip.NewWriter(file)
	archive.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.BestCompression)
	})
	err = fs.WalkDir(src, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == "." {
			return err
		}
		// Match the exclusions of //go:embed static.
		if strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), "_") {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("zipstatic: %q is not a regular file", path)
		}

		input, err := src.Open(path)
		if err != nil {
			return err
		}
		defer input.Close()

		out, err := archive.CreateHeader(&zip.FileHeader{
			Name:     path,
			Method:   zip.Deflate,
			Modified: time.Unix(0, 0).UTC(), // net/http treats the Unix epoch as unset.
		})
		if err != nil {
			return err
		}
		_, err = io.Copy(out, input)
		return err
	})
	if err != nil {
		return err
	}
	return archive.Close()
}
