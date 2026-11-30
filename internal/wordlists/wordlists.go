// Package wordlists locates DirRunner's bundled wordlists and, when they are
// missing (e.g. a standalone binary downloaded from the releases page), offers
// to download them into ~/.dirrunner/wordlist.
package wordlists

import (
	"archive/zip"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DownloadURL is the archive with the default wordlists. It can be overridden
// at build time via -ldflags "-X dirrunner/internal/wordlists.DownloadURL=...".
var DownloadURL = "https://github.com/SP34RH3AD/DirRunner/raw/refs/heads/main/wordlist.zip"

const (
	localDir        = "wordlist"
	maxArchiveBytes = 256 << 20 // 256 MiB
	maxFileBytes    = 128 << 20 // 128 MiB per extracted file
)

// HomeDir returns the DirRunner data directory: $DIRRUNNER_HOME if set,
// otherwise ~/.dirrunner.
func HomeDir() (string, error) {
	if h := os.Getenv("DIRRUNNER_HOME"); h != "" {
		return h, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".dirrunner"), nil
}

// Dir returns the directory where downloaded wordlists live.
func Dir() (string, error) {
	h, err := HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, localDir), nil
}

// Default returns the default location of a bundled wordlist,
// e.g. Default("directory.txt") -> ~/.dirrunner/wordlist/directory.txt.
func Default(name string) string {
	dir, err := Dir()
	if err != nil {
		return filepath.Join(localDir, name)
	}
	return filepath.Join(dir, name)
}

// isDefault reports whether p points into the default wordlist directory
// (or uses the legacy relative "wordlist/<name>" form).
func isDefault(p string) bool {
	if rel := filepath.ToSlash(filepath.Clean(p)); strings.HasPrefix(rel, localDir+"/") {
		return true
	}
	dir, err := Dir()
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && !strings.HasPrefix(rel, "..")
}

// Resolve maps a wordlist path to an existing file. If p exists it is returned
// unchanged. A default path that is missing is also looked up in ./wordlist
// (running from a source checkout), and the legacy "wordlist/<name>" form is
// looked up in ~/.dirrunner/wordlist. Otherwise p is returned unchanged.
func Resolve(p string) string {
	if p == "" || exists(p) || !isDefault(p) {
		return p
	}
	dir, err := Dir()
	if err != nil {
		return p
	}
	var name string
	if rel, err := filepath.Rel(dir, p); err == nil && !strings.HasPrefix(rel, "..") {
		name = rel
	} else {
		name = strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), localDir+"/")
	}
	for _, c := range []string{filepath.Join(dir, name), filepath.Join(localDir, name)} {
		if exists(c) {
			return c
		}
	}
	return p
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

var (
	ctx   = context.Background()
	asked bool
	askMu sync.Mutex
)

// SetContext sets the context used for downloads triggered by Prepare.
func SetContext(c context.Context) { ctx = c }

// Prepare returns the path to read for wordlist p. When p is a default
// wordlist that is missing, it asks once (on a terminal) whether to download
// the default wordlists; if the user declines or there is no terminal, it
// returns an error suggesting `dirrunner update-wordlists` or -w FILE.
func Prepare(p string) (string, error) {
	r := Resolve(p)
	if r == "" || exists(r) {
		return r, nil
	}
	if !isDefault(p) {
		return p, fmt.Errorf("wordlist %q not found; check the path, or omit the flag to use the default wordlists", p)
	}
	askMu.Lock()
	if !asked {
		asked = true
		if err := ask(); err != nil {
			askMu.Unlock()
			return p, err
		}
	}
	askMu.Unlock()
	if r = Resolve(p); exists(r) {
		return r, nil
	}
	dir, _ := Dir()
	return p, fmt.Errorf("default wordlist %q not found.\n"+
		"    Download the defaults with: dirrunner update-wordlists\n"+
		"    (or extract %s into %s)\n"+
		"    Or use your own wordlist with: -w /path/to/wordlist.txt", filepath.Base(p), DownloadURL, dir)
}

// ask prompts the user to download the default wordlists. It does nothing
// when stdin/stderr are not terminals (pipes, CI).
func ask() error {
	if !isTerminal(os.Stdin) || !isTerminal(os.Stderr) {
		return nil
	}
	dir, err := Dir()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[?] Default wordlists not found in %s\n", dir)
	fmt.Fprintf(os.Stderr, "[?] Download them now from %s ? [Y/n] ", DownloadURL)
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "", "y", "yes", "s", "si", "sí":
		return Download(ctx)
	}
	return nil
}

// Download fetches the wordlist archive and installs it into Dir(),
// replacing any previous copy.
func Download(ctx context.Context) error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "[*] Downloading wordlists from %s\n", DownloadURL)
	tmpZip, err := os.CreateTemp(filepath.Dir(dir), "wordlist-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmpZip.Name())
	defer tmpZip.Close()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "dirrunner-wordlist-updater")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download wordlists: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download wordlists: unexpected HTTP status %s", resp.Status)
	}
	n, err := io.Copy(tmpZip, io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return fmt.Errorf("download wordlists: %w", err)
	}
	if n > maxArchiveBytes {
		return errors.New("download wordlists: archive too large")
	}
	if err := tmpZip.Close(); err != nil {
		return err
	}

	staging, err := os.MkdirTemp(filepath.Dir(dir), "wordlist-new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	count, err := extract(tmpZip.Name(), staging)
	if err != nil {
		return err
	}
	if count == 0 {
		return errors.New("download wordlists: archive contains no .txt files")
	}

	// Swap the new directory into place.
	old := dir + ".old"
	_ = os.RemoveAll(old)
	if _, err := os.Stat(dir); err == nil {
		if err := os.Rename(dir, old); err != nil {
			return err
		}
	}
	if err := os.Rename(staging, dir); err != nil {
		_ = os.Rename(old, dir)
		return err
	}
	_ = os.RemoveAll(old)
	fmt.Fprintf(os.Stderr, "[+] Installed %d wordlists into %s\n", count, dir)
	return nil
}

// extract copies the .txt files of the archive into dest. A leading
// "wordlist/" directory is stripped, macOS metadata is skipped, and entries
// that would escape dest (zip-slip) are rejected.
func extract(zipPath, dest string) (int, error) {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return 0, fmt.Errorf("open wordlist archive: %w", err)
	}
	defer r.Close()

	count := 0
	for _, f := range r.File {
		name := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if f.FileInfo().IsDir() || !strings.HasSuffix(name, ".txt") {
			continue
		}
		if strings.HasPrefix(name, "__MACOSX/") || strings.HasPrefix(path.Base(name), "._") {
			continue
		}
		name = strings.TrimPrefix(name, localDir+"/")
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return count, fmt.Errorf("unsafe path in archive: %q", f.Name)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if rel, err := filepath.Rel(dest, target); err != nil || strings.HasPrefix(rel, "..") {
			return count, fmt.Errorf("unsafe path in archive: %q", f.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return count, err
		}
		if err := extractFile(f, target); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func extractFile(f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(rc, maxFileBytes+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxFileBytes {
		err = fmt.Errorf("file too large in archive: %q", f.Name)
	}
	return err
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
