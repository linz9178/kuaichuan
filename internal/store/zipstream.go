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
// Root symlinks/junctions explicitly chosen by the user are resolved once; nested symlinks are skipped.
// Central directory is written only when every entry succeeds so broken streams never appear valid.
func StreamFolderZip(w io.Writer, dirPath string) error {
	realDir, err := resolveRealPath(dirPath)
	if err != nil {
		return err
	}
	info, err := os.Stat(realDir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("path is not a directory")
	}

	zw := zip.NewWriter(w)
	buf := make([]byte, zipCopyBufSize)
	if err := writeDirToZip(zw, realDir, "", buf); err != nil {
		return err
	}
	return zw.Close()
}

// StreamBatchZip streams multiple files, images, and folders into one uncompressed (Store) ZIP archive.
// Any missing, unreadable, or truncated entry aborts without writing a valid central directory.
func StreamBatchZip(w io.Writer, items []Item) error {
	if len(items) == 0 {
		return errors.New("no items to package")
	}
	zw := zip.NewWriter(w)
	buf := make([]byte, zipCopyBufSize)
	used := make(map[string]struct{})
	written := 0

	for _, it := range items {
		if it.LocalPath == "" {
			return fmt.Errorf("item %s has empty local path", it.ID)
		}
		if it.Kind == KindFolder {
			realDir, err := resolveRealPath(it.LocalPath)
			if err != nil {
				return err
			}
			fi, err := os.Stat(realDir)
			if err != nil {
				return err
			}
			if !fi.IsDir() {
				return fmt.Errorf("folder item %s is no longer a directory", it.Name)
			}
			folderName := uniqueZipName(used, SanitizeFilename(it.Name))
			if err := writeDirToZip(zw, realDir, folderName, buf); err != nil {
				return err
			}
			written++
			continue
		}

		if it.Kind == KindFile || it.Kind == KindImage {
			fileName := uniqueZipName(used, SanitizeFilename(it.Name))
			if err := writeFileToZip(zw, it.LocalPath, fileName, buf); err != nil {
				return err
			}
			written++
		}
	}
	if written == 0 {
		return errors.New("no valid items to package")
	}
	return zw.Close()
}

func writeDirToZip(zw *zip.Writer, dirPath, prefix string, buf []byte) error {
	return filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == dirPath {
			if prefix != "" {
				fi, err := d.Info()
				if err != nil {
					return err
				}
				hdr := &zip.FileHeader{
					Name:   prefix + "/",
					Method: zip.Store,
					Flags:  0x800,
				}
				hdr.Modified = fi.ModTime()
				_, err = zw.CreateHeader(hdr)
				return err
			}
			return nil
		}
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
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

		return writeFileToZip(zw, p, relSlash, buf)
	})
}

func writeFileToZip(zw *zip.Writer, filePath, zipName string, buf []byte) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("expected regular file for %s, got directory", zipName)
	}
	expectedSize := fi.Size()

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
	n, err := io.CopyBuffer(entryW, f, buf)
	if err != nil {
		return err
	}
	if n != expectedSize {
		return fmt.Errorf("file %s size changed while streaming (%d != %d)", zipName, n, expectedSize)
	}
	return nil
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
