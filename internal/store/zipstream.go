package store

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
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
	if err := writeDirToZip(zw, dirPath, "", buf); err != nil {
		return err
	}
	return zw.Close()
}

// StreamBatchZip streams multiple files, images, and folders into one uncompressed (Store) ZIP archive.
func StreamBatchZip(w io.Writer, items []Item) error {
	if len(items) == 0 {
		return errors.New("no items to package")
	}
	zw := zip.NewWriter(w)
	defer zw.Close()

	buf := make([]byte, zipCopyBufSize)
	used := make(map[string]struct{})

	for _, it := range items {
		if it.LocalPath == "" {
			continue
		}
		if it.Kind == KindFolder {
			fi, err := os.Stat(it.LocalPath)
			if err != nil || !fi.IsDir() {
				continue
			}
			folderName := uniqueZipName(used, SanitizeFilename(it.Name))
			if err := writeDirToZip(zw, it.LocalPath, folderName, buf); err != nil {
				return err
			}
			continue
		}

		if it.Kind == KindFile || it.Kind == KindImage {
			fi, err := os.Stat(it.LocalPath)
			if err != nil || fi.IsDir() {
				continue
			}
			fileName := uniqueZipName(used, SanitizeFilename(it.Name))
			if err := writeFileToZip(zw, it.LocalPath, fileName, fi, buf); err != nil {
				return err
			}
		}
	}
	return zw.Close()
}

func writeDirToZip(zw *zip.Writer, dirPath, prefix string, buf []byte) error {
	return filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrPermission) {
				return nil
			}
			return walkErr
		}
		if p == dirPath {
			if prefix != "" {
				if fi, err := d.Info(); err == nil {
					hdr := &zip.FileHeader{
						Name:   prefix + "/",
						Method: zip.Store,
						Flags:  0x800,
					}
					hdr.Modified = fi.ModTime()
					_, err := zw.CreateHeader(hdr)
					return err
				}
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		rel, err := filepath.Rel(dirPath, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if prefix != "" {
			relSlash = path.Join(prefix, relSlash)
		}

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
				Flags:  0x800,
			}
			hdr.Modified = fi.ModTime()
			_, err := zw.CreateHeader(hdr)
			return err
		}

		return writeFileToZip(zw, p, relSlash, fi, buf)
	})
}

func writeFileToZip(zw *zip.Writer, filePath, zipName string, fi os.FileInfo, buf []byte) error {
	f, err := os.Open(filePath)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	hdr, err := zip.FileInfoHeader(fi)
	if err != nil {
		return err
	}
	hdr.Name = zipName
	hdr.Method = zip.Store
	hdr.Flags |= 0x800

	entryW, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = io.CopyBuffer(entryW, f, buf)
	return err
}

func uniqueZipName(used map[string]struct{}, name string) string {
	lower := strings.ToLower(name)
	if _, exists := used[lower]; !exists {
		used[lower] = struct{}{}
		return name
	}
	ext := path.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s (%d)%s", base, i, ext)
		candLower := strings.ToLower(cand)
		if _, exists := used[candLower]; !exists {
			used[candLower] = struct{}{}
			return cand
		}
	}
	return name
}
