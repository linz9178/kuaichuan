package store

import (
	"archive/zip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

const zipCopyBufSize = 256 * 1024

// StreamFolderZip writes dirPath as an uncompressed (Store) UTF-8 ZIP archive directly to w.
func StreamFolderZip(w io.Writer, dirPath string) error {
	info, err := os.Stat(dirPath)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("path is not a directory")
	}

	zw := zip.NewWriter(w)
	defer zw.Close()

	buf := make([]byte, zipCopyBufSize)
	err = filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if path == dirPath {
			return nil
		}
		// Skip symbolic links to prevent infinite loops or escaping the folder.
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		rel, err := filepath.Rel(dirPath, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)

		fi, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return nil
			}
			return err
		}

		if d.IsDir() {
			hdr := &zip.FileHeader{
				Name:   relSlash + "/",
				Method: zip.Store,
				Flags:  0x800, // UTF-8 filename encoding
			}
			hdr.Modified = fi.ModTime()
			_, err := zw.CreateHeader(hdr)
			return err
		}

		f, err := os.Open(path)
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return nil
			}
			return err
		}
		defer f.Close()

		hdr, err := zip.FileInfoHeader(fi)
		if err != nil {
			return err
		}
		hdr.Name = relSlash
		hdr.Method = zip.Store
		hdr.Flags |= 0x800

		entryW, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		_, err = io.CopyBuffer(entryW, f, buf)
		return err
	})
	if err != nil {
		return err
	}
	return zw.Close()
}
