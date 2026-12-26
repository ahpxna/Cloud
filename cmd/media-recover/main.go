// media-recover decrypts originals without a database.
package main

import (
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"family-photo-cloud/internal/vault"
)

func main() {
	mediaRoot := flag.String("media-root", "", "media directory containing originals/")
	keyFile := flag.String("key", "", "media key file")
	output := flag.String("output", "", "directory for plaintext originals")
	flag.Parse()
	if *mediaRoot == "" || *keyFile == "" || *output == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*mediaRoot, *keyFile, *output); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(mediaRoot, keyFile, output string) error {
	key, err := vault.LoadKey(keyFile)
	if err != nil {
		return err
	}
	source, err := filepath.EvalSymlinks(filepath.Join(mediaRoot, "originals"))
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", source)
	}
	if err := os.MkdirAll(output, 0o700); err != nil {
		return err
	}
	target, err := os.OpenRoot(output)
	if err != nil {
		return err
	}
	defer target.Close()

	resolved, err := filepath.EvalSymlinks(output)
	if err != nil {
		return err
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return err
	}
	if relative, err := filepath.Rel(source, resolved); err != nil || filepath.IsLocal(relative) {
		return errors.New("output must be outside the originals directory")
	}

	var recovered, failed int
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			return nil
		}
		if err == nil {
			if entry.Type().IsRegular() {
				err = recoverOriginal(key, path, target)
			} else {
				err = errors.New("expected a regular file")
			}
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			failed++
		} else {
			recovered++
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("Recovered %d original(s).\n", recovered)
	if failed > 0 {
		return fmt.Errorf("%d original(s) or paths could not be recovered", failed)
	}
	return nil
}

func recoverOriginal(key *vault.Key, path string, output *os.Root) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	owner, err := vault.Owner(file)
	if err != nil {
		file.Close()
		return err
	}
	reader, err := key.Open(file, owner)
	if err != nil {
		file.Close()
		return err
	}
	defer reader.Close()

	var header [512]byte
	n, err := reader.ReadAt(header[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	name := filepath.Base(path) + extension(header[:n])
	if err := output.MkdirAll(owner, 0o700); err != nil {
		return err
	}
	temporary := filepath.Join(owner, ".recover-"+rand.Text())
	staged, err := output.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer output.Remove(temporary)
	_, copyErr := io.Copy(staged, reader)
	if copyErr != nil {
		staged.Close()
		return copyErr
	}
	syncErr := staged.Sync()
	if err := errors.Join(syncErr, staged.Close()); err != nil {
		return err
	}
	return output.Link(temporary, filepath.Join(owner, name))
}

func extension(header []byte) string {
	if len(header) >= 12 && string(header[4:8]) == "ftyp" {
		brand := string(header[8:12])
		switch brand {
		case "qt  ":
			return ".mov"
		case "heic", "heix", "hevc", "hevx", "heim", "heis":
			return ".heic"
		case "mif1", "msf1":
			return ".heif"
		case "avif", "avis":
			return ".avif"
		case "M4V ":
			return ".m4v"
		case "M4A ":
			return ".m4a"
		}
		if strings.HasPrefix(brand, "3gp") {
			return ".3gp"
		}
	}
	if len(header) >= 8 {
		switch string(header[4:8]) {
		case "moov", "wide", "mdat":
			return ".mov"
		}
	}
	if len(header) >= 4 && (string(header[:4]) == "II*\x00" || string(header[:4]) == "MM\x00*") {
		return ".tiff"
	}
	switch mediaType := http.DetectContentType(header); mediaType {
	case "image/jpeg":
		return ".jpg"
	case "image/png", "image/gif", "image/webp", "image/bmp", "video/mp4", "video/webm":
		return "." + strings.SplitN(mediaType, "/", 2)[1]
	case "image/x-icon":
		return ".ico"
	default:
		return ".bin"
	}
}
