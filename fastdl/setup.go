package fastdl

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lrstanley/go-ytdlp"
)

// aria2 official release for Windows amd64 (1.37.0).
const aria2WinURL = "https://github.com/aria2/aria2/releases/download/release-1.37.0/aria2-1.37.0-win-64bit-build1.zip"

// Per-tool ceilings. ffmpeg is a ~90 MB archive on a slow line; everything
// else finishes in seconds. Separate budgets mean a slow ffmpeg pull never
// eats the time yt-dlp needs.
const (
	ytdlpInstallTimeout  = 5 * time.Minute
	ffmpegInstallTimeout = 15 * time.Minute
	aria2InstallTimeout  = 5 * time.Minute
)

// setupTools prepares yt-dlp, ffmpeg and aria2c:
//   - yt-dlp: go-ytdlp managed install (checksum-validated)
//   - ffmpeg: go-ytdlp managed install (used for merge/convert)
//   - aria2c: PATH lookup, else download official build into the app bin dir
//
// Every step is best-effort with one retry: a missing tool downgrades the
// engine instead of failing the boot outright.
func setupTools(cfg *Config) error {
	var firstErr error
	note := func(err error) {
		if err == nil {
			return
		}
		if firstErr == nil {
			firstErr = err
		}
		log.Printf("tool setup: %v", err)
	}

	// 0. JS runtime for yt-dlp's YouTube signature work (node / bun / deno).
	cfg.JSRuntime = detectJSRuntime()
	if cfg.JSRuntime != "" {
		setJSRuntime(cfg.JSRuntime)
		log.Printf("tool setup: using JS runtime %q for yt-dlp", cfg.JSRuntime)
	}

	// 1. yt-dlp — required for resolving. Auto-install into the go-ytdlp
	// cache. The managed binary is versioned (yt-dlp-2026.10.21.exe).
	if !hasYtdlp(cacheDirOrEmpty()) {
		err := retry(2, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), ytdlpInstallTimeout)
			defer cancel()
			return installYtdlp(ctx)
		})
		note(err)
	}
	cfg.YtdlpOK = hasYtdlp(cacheDirOrEmpty())

	// 2. ffmpeg — PATH first, then managed install.
	if p, err := lookPath("ffmpeg"); err == nil {
		cfg.FfmpegPath = p
	} else {
		cfg.FfmpegPath = managedFfmpeg()
		if cfg.FfmpegPath == "" {
			err := retry(2, func() error {
				ctx, cancel := context.WithTimeout(context.Background(), ffmpegInstallTimeout)
				defer cancel()
				return installFFmpeg(ctx)
			})
			note(err)
			cfg.FfmpegPath = managedFfmpeg()
		}
	}

	// 3. aria2c — PATH first, else download the official build (Windows).
	if p, err := lookPath("aria2c"); err == nil {
		cfg.Aria2cPath = p
	} else if runtime.GOOS == "windows" {
		err := retry(2, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), aria2InstallTimeout)
			defer cancel()
			_, e := ensureAria2Windows(ctx)
			return e
		})
		if err != nil {
			note(fmt.Errorf("aria2 unavailable, native engine will be used: %w", err))
		} else {
			cfg.Aria2cPath, _ = lookPath("aria2c")
			if cfg.Aria2cPath == "" {
				if p, ok := aria2InstalledPath(); ok {
					cfg.Aria2cPath = p
				}
			}
		}
	} else {
		note(fmt.Errorf("aria2 unavailable, native engine will be used"))
	}

	return firstErr
}

// detectJSRuntime returns the first supported JS interpreter found on PATH.
// yt-dlp uses it to solve YouTube's player signature challenges; without one
// some formats are silently missing.
func detectJSRuntime() string {
	for _, name := range []string{"deno", "node", "bun"} {
		if _, err := exec.LookPath(name); err == nil {
			return name
		}
	}
	return ""
}

// retry runs fn up to attempts times with a short backoff.
func retry(attempts int, fn func() error) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = fn(); err == nil {
			return nil
		}
		if i < attempts-1 {
			time.Sleep(time.Duration(i+1) * 1500 * time.Millisecond)
		}
	}
	return err
}

// installYtdlp uses the library installer but recovers from its panic wrapper.
func installYtdlp(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("yt-dlp install panic: %v", r)
		}
	}()
	ytdlp.MustInstall(ctx, nil)
	if !hasYtdlp(cacheDirOrEmpty()) {
		return fmt.Errorf("yt-dlp binary missing after install")
	}
	return nil
}

// installFFmpeg fetches the managed ffmpeg build itself. The library's own
// installer caps the HTTP client at 30 s, which a ~150 MB archive never
// meets on a normal line, so the download runs on our context budget here.
func installFFmpeg(ctx context.Context) error {
	cacheDir, err := ytdlp.GetCacheDir()
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		// Non-Windows platforms keep the library path (tar.xz layouts vary).
		return installFFmpegViaLibrary(ctx)
	}
	return installFFmpegWindows(ctx, cacheDir)
}

// installFFmpegWindows downloads the BtbN GPL build and extracts
// ffmpeg.exe + ffprobe.exe straight into the cache dir.
func installFFmpegWindows(ctx context.Context, cacheDir string) error {
	arch := "win64"
	if runtime.GOARCH == "arm64" {
		arch = "winarm64"
	}
	url := fmt.Sprintf("https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-master-latest-%s-gpl.zip", arch)

	zipPath := filepath.Join(cacheDir, "ffmpeg-download.zip")
	_ = os.Remove(zipPath)
	if err := downloadFile(ctx, url, zipPath); err != nil {
		return fmt.Errorf("ffmpeg download: %w", err)
	}
	defer os.Remove(zipPath)

	for _, name := range []string{"ffmpeg.exe", "ffprobe.exe"} {
		if err := extractZipSuffix(zipPath, "/"+name, filepath.Join(cacheDir, name)); err != nil {
			return fmt.Errorf("ffmpeg extract %s: %w", name, err)
		}
	}
	if managedFfmpeg() == "" {
		return fmt.Errorf("ffmpeg.exe missing after extract")
	}
	return nil
}

// installFFmpegViaLibrary is the panic-safe wrapper for non-Windows hosts.
func installFFmpegViaLibrary(ctx context.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ffmpeg install panic: %v", r)
		}
	}()
	ytdlp.MustInstallFFmpeg(ctx, nil)
	if managedFfmpeg() == "" {
		return fmt.Errorf("ffmpeg binary missing after install")
	}
	return nil
}

// extractZipSuffix writes the first archive entry ending in suffix to dst.
func extractZipSuffix(zipPath, suffix, dst string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, f := range r.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), strings.ToLower(suffix)) {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		defer rc.Close()
		out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, rc)
		return err
	}
	return fmt.Errorf("entry %s not found in archive", suffix)
}

// managedFfmpeg returns the managed ffmpeg path when present.
func managedFfmpeg() string {
	cacheDir, err := ytdlp.GetCacheDir()
	if err != nil {
		return ""
	}
	p := filepath.Join(cacheDir, "ffmpeg"+exeSuffix())
	if _, statErr := os.Stat(p); statErr == nil {
		return p
	}
	return ""
}

// aria2InstalledPath returns the managed aria2c path when present.
func aria2InstalledPath() (string, bool) {
	binDir, err := appBinDir()
	if err != nil {
		return "", false
	}
	p := filepath.Join(binDir, "aria2c.exe")
	if _, statErr := os.Stat(p); statErr == nil {
		return p, true
	}
	return "", false
}

// ensureAria2Windows downloads and extracts aria2c.exe into ~/.ytblaze/bin.
func ensureAria2Windows(ctx context.Context) (string, error) {
	binDir, err := appBinDir()
	if err != nil {
		return "", err
	}
	exe := filepath.Join(binDir, "aria2c.exe")
	if _, err := os.Stat(exe); err == nil {
		return exe, nil
	}

	zipPath := filepath.Join(binDir, "aria2.zip")
	_ = os.Remove(zipPath) // clear partial from an interrupted run
	if err := downloadFile(ctx, aria2WinURL, zipPath); err != nil {
		return "", fmt.Errorf("aria2 download failed: %w", err)
	}
	defer os.Remove(zipPath)

	if err := extractZipEntry(zipPath, "aria2-1.37.0-win-64bit-build1/aria2c.exe", exe); err != nil {
		return "", fmt.Errorf("aria2 extract failed: %w", err)
	}
	return exe, nil
}

func appBinDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".ytblaze", "bin")
	return dir, os.MkdirAll(dir, 0755)
}

func downloadFile(ctx context.Context, url, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

// extractZipEntry pulls one file out of a zip archive.
func extractZipEntry(zipPath, entry, dst string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, f := range r.File {
		if strings.EqualFold(f.Name, entry) {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
			if err != nil {
				return err
			}
			defer out.Close()
			_, err = io.Copy(out, rc)
			return err
		}
	}
	return fmt.Errorf("entry %s not found in zip", entry)
}

func lookPath(name string) (string, error) {
	// os/exec LookPath with .exe handled automatically on Windows.
	return exec.LookPath(name)
}

// cacheDirOrEmpty returns the go-ytdlp cache dir or "" on error.
func cacheDirOrEmpty() string {
	d, err := ytdlp.GetCacheDir()
	if err != nil {
		return ""
	}
	return d
}

// hasYtdlp reports whether a yt-dlp binary (any version) exists in dir.
func hasYtdlp(dir string) bool {
	if dir == "" {
		return false
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "yt-dlp*"+exeSuffix()))
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}
