package fastdl

import (
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

// Backend wires the download manager, history, and HTTP API together.
type Backend struct {
	cfg     *Config
	manager *DownloadManager
	history *History
	aria2   *aria2Daemon
	router  *gin.Engine

	settingsMu sync.RWMutex
	settings   Settings

	sseMu      sync.Mutex
	sseClients map[chan []byte]struct{}

	est estimator // serializes yt-dlp resolves + caches last result
}

// NewBackend sets up tools (yt-dlp, ffmpeg, aria2) and builds the API.
func NewBackend(cfg *Config) (*Backend, error) {
	settings := LoadSettings()
	if cfg.OutputDir == "" {
		cfg.OutputDir = settings.OutputDir
	}

	b := &Backend{
		cfg:        cfg,
		settings:   settings,
		history:    LoadHistory(cfg.OutputDir),
		sseClients: make(map[chan []byte]struct{}),
	}

	// Setup tools: yt-dlp (auto-install), ffmpeg (auto-install), aria2 (PATH).
	if err := setupTools(cfg); err != nil {
		log.Printf("tool setup warning: %v", err)
	}

	// Start aria2 RPC daemon when the binary is available. A stale daemon can
	// still own the default port (crash / killed parent), so fall back to a
	// free port instead of silently dropping to the native engine.
	if cfg.Aria2cPath != "" {
		daemon, err := StartAria2(cfg.Aria2cPath, cfg.Aria2Port, cfg.Aria2Secret)
		if err != nil {
			if alt, perr := pickFreePort(); perr == nil {
				cfg.Aria2Port = alt
				daemon, err = StartAria2(cfg.Aria2cPath, cfg.Aria2Port, cfg.Aria2Secret)
			}
		}
		if err != nil {
			log.Printf("aria2 daemon warning: %v (will use native engine)", err)
		} else {
			b.aria2 = daemon
		}
	}

	b.manager = NewDownloadManager(cfg, b.aria2, b.history, b.getSettings)
	b.manager.onUpdate = b.broadcastProgress

	_ = os.MkdirAll(settings.OutputDir, 0755)

	b.buildRouter()
	return b, nil
}

// Run starts the HTTP server (blocking) on cfg.Addr().
func (b *Backend) Run() error {
	return b.router.Run(b.cfg.Addr())
}

// Serve runs the HTTP server on a pre-bound listener (race-free port
// ownership for the desktop app).
func (b *Backend) Serve(l net.Listener) error {
	return b.router.RunListener(l)
}

// Shutdown stops the aria2 daemon.
func (b *Backend) Shutdown() {
	if b.aria2 != nil {
		_ = b.aria2.Stop()
	}
}

// getSettings returns a copy of the current settings.
func (b *Backend) getSettings() Settings {
	b.settingsMu.RLock()
	defer b.settingsMu.RUnlock()
	return b.settings
}

// OutputDir returns the live downloads folder (settings-aware).
func (b *Backend) OutputDir() string {
	return b.getSettings().OutputDir
}

// applySettings persists new settings and applies them to the running app.
func (b *Backend) applySettings(s Settings) (Settings, error) {
	saved, err := SaveSettings(s)
	if err != nil {
		return b.getSettings(), err
	}
	b.settingsMu.Lock()
	b.settings = saved
	b.settingsMu.Unlock()

	b.cfg.OutputDir = saved.OutputDir
	_ = os.MkdirAll(saved.OutputDir, 0755)
	if b.manager != nil {
		b.manager.ApplySettings()
	}
	return saved, nil
}

// ProgressEvent is what /api/progress/stream emits. It carries the full
// in-memory download list so the queue UI can render parallel downloads, and
// terminal states (finished / failed / cancelled) so the client always gets
// a final event instead of a silent "idle".
type ProgressEvent struct {
	Active      bool            `json:"active"`
	ActiveCount int             `json:"active_count"`
	Progress    float64         `json:"progress"`
	Speed       string          `json:"speed"`
	SpeedBps    int64           `json:"speed_bps"`
	ETA         string          `json:"eta"`
	Status      string          `json:"status"`
	Title       string          `json:"title,omitempty"`
	Download    *DownloadInfo   `json:"download,omitempty"`
	Downloads   []*DownloadInfo `json:"downloads"`
}

// currentEvent builds the aggregate progress event from the manager.
func (b *Backend) currentEvent() ProgressEvent {
	list := b.manager.ListDownloads()

	var speed int64
	activeCount := 0
	var featured *DownloadInfo
	for _, d := range list {
		if d.IsActive() {
			activeCount++
		}
		if d.Status == "downloading" {
			speed += d.SpeedBps
		}
		switch d.Status {
		case "downloading", "merging":
			if featured == nil || d.UpdatedAt.After(featured.UpdatedAt) {
				featured = d
			}
		}
	}
	if featured == nil {
		for _, d := range list {
			if d.IsActive() {
				featured = d
				break
			}
		}
	}
	if featured == nil && len(list) > 0 {
		// No active work: surface the most recently updated terminal item so
		// the client can show "finished" / "failed" / "cancelled".
		featured = list[0]
	}

	ev := ProgressEvent{
		Active:      activeCount > 0,
		ActiveCount: activeCount,
		Speed:       humanSpeed(speed),
		SpeedBps:    speed,
		Downloads:   list,
	}
	if featured != nil {
		ev.Status = featured.Status
		ev.Title = featured.Title
		ev.ETA = featured.ETA
		ev.Progress = featured.Progress
		ev.Download = featured
		if ev.ETA == "" {
			ev.ETA = "—"
		}
	} else {
		ev.Status = "idle"
		ev.ETA = "—"
	}
	return ev
}

func (b *Backend) broadcastProgress(*DownloadInfo) {
	ev := b.currentEvent()
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	b.sseMu.Lock()
	for ch := range b.sseClients {
		select {
		case ch <- data:
		default: // drop if client is slow; next tick will refresh
		}
	}
	b.sseMu.Unlock()
}

func (b *Backend) buildRouter() {
	if b.cfg.Host == "127.0.0.1" {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	r.Use(gin.Recovery())

	// CORS for the webview/dev server.
	r.Use(func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if c.Request.Method == http.MethodOptions {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	})

	api := r.Group("/api")
	{
		// Health: reports which engines are live (drives the GO/YTDLP badges).
		api.GET("/health", func(c *gin.Context) {
			aria2OK := b.aria2 != nil
			c.JSON(http.StatusOK, gin.H{
				"status":  "ok",
				"version": Version,
				"tools": gin.H{
					"ytdlp":  b.cfg.YtdlpOK,
					"ffmpeg": b.cfg.FfmpegPath != "",
					"aria2":  aria2OK,
				},
				"engine": gin.H{
					"aria2":  aria2OK,
					"native": true,
				},
				"output_dir": b.OutputDir(),
				"settings":   b.getSettings(),
				"active":     b.manager.ActiveCount(),
			})
		})

		// Size estimates for every quality / audio-only variant (MB badge).
		api.POST("/estimate", b.handleEstimate)

		// Start a download.
		api.POST("/download", func(c *gin.Context) {
			var req DownloadRequest
			if err := c.ShouldBindJSON(&req); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			info, err := b.manager.StartDownload(&req)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusAccepted, info)
		})

		// List all downloads.
		api.GET("/downloads", func(c *gin.Context) {
			c.JSON(http.StatusOK, b.manager.ListDownloads())
		})

		// One download.
		api.GET("/downloads/:id", func(c *gin.Context) {
			info, ok := b.manager.GetDownload(c.Param("id"))
			if !ok {
				c.JSON(http.StatusNotFound, gin.H{"error": "download not found"})
				return
			}
			c.JSON(http.StatusOK, info)
		})

		// Cancel an active download, or dismiss a finished one.
		api.DELETE("/downloads/:id", func(c *gin.Context) {
			id := c.Param("id")
			info, ok := b.manager.GetDownload(id)
			if !ok {
				c.JSON(http.StatusNotFound, gin.H{"error": "download not found"})
				return
			}
			if info.IsActive() {
				if err := b.manager.CancelDownload(id); err != nil {
					c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
					return
				}
				c.JSON(http.StatusOK, gin.H{"status": "cancelled"})
				return
			}
			if err := b.manager.Dismiss(id); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, gin.H{"status": "dismissed"})
		})

		// Retry a failed / cancelled download with its original options.
		api.POST("/downloads/:id/retry", func(c *gin.Context) {
			info, err := b.manager.Retry(c.Param("id"))
			if err != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusAccepted, info)
		})

		// Open the finished file in its default player.
		api.POST("/downloads/:id/open", func(c *gin.Context) {
			info, ok := b.manager.GetDownload(c.Param("id"))
			if !ok || info.FilePath == "" {
				c.JSON(http.StatusNotFound, gin.H{"error": "file not ready"})
				return
			}
			if err := openFile(info.FilePath); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, gin.H{"status": "opened"})
		})

		// Reveal the finished file in Explorer.
		api.POST("/downloads/:id/reveal", func(c *gin.Context) {
			info, ok := b.manager.GetDownload(c.Param("id"))
			if !ok || info.FilePath == "" {
				c.JSON(http.StatusNotFound, gin.H{"error": "file not ready"})
				return
			}
			if err := revealFile(info.FilePath); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, gin.H{"status": "revealed"})
		})

		// Aggregate progress snapshot (for polling clients).
		api.GET("/progress", func(c *gin.Context) {
			c.JSON(http.StatusOK, b.currentEvent())
		})

		// Live progress stream (SSE) — speedometer, progress bar, shimmer ray.
		api.GET("/progress/stream", func(c *gin.Context) {
			flusher, ok := c.Writer.(http.Flusher)
			if !ok {
				c.Status(http.StatusInternalServerError)
				return
			}
			c.Writer.Header().Set("Content-Type", "text/event-stream")
			c.Writer.Header().Set("Cache-Control", "no-cache")
			c.Writer.Header().Set("Connection", "keep-alive")
			c.Writer.Header().Set("X-Accel-Buffering", "no")

			ch := make(chan []byte, 8)
			b.sseMu.Lock()
			b.sseClients[ch] = struct{}{}
			b.sseMu.Unlock()

			defer func() {
				b.sseMu.Lock()
				delete(b.sseClients, ch)
				b.sseMu.Unlock()
				close(ch)
			}()

			// send current state immediately
			if data, err := json.Marshal(b.currentEvent()); err == nil {
				fmt.Fprintf(c.Writer, "data: %s\n\n", data)
				flusher.Flush()
			}

			notify := c.Request.Context().Done()
			for {
				select {
				case <-notify:
					return
				case data, ok := <-ch:
					if !ok {
						return
					}
					fmt.Fprintf(c.Writer, "data: %s\n\n", data)
					flusher.Flush()
				}
			}
		})

		// History (HISTORY panel).
		api.GET("/history", func(c *gin.Context) {
			c.JSON(http.StatusOK, b.history.List())
		})

		api.DELETE("/history/:id", func(c *gin.Context) {
			if !b.history.Remove(c.Param("id")) {
				c.JSON(http.StatusNotFound, gin.H{"error": "entry not found"})
				return
			}
			c.JSON(http.StatusOK, gin.H{"status": "removed"})
		})

		// RESET CLEAR button.
		api.DELETE("/history", func(c *gin.Context) {
			b.history.Clear()
			c.JSON(http.StatusOK, gin.H{"status": "cleared"})
		})

		// Settings.
		api.GET("/settings", func(c *gin.Context) {
			c.JSON(http.StatusOK, b.getSettings())
		})

		api.PUT("/settings", func(c *gin.Context) {
			var incoming Settings
			if err := c.ShouldBindJSON(&incoming); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			saved, err := b.applySettings(incoming)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, saved)
		})
	}

	// Serve the frontend (single-binary desktop mode / standalone server).
	// Explicit file routes: a catch-all "/" wildcard conflicts with /api in
	// gin's router, and StaticFile("/") would answer every path with HTML.
	r.Static("/assets", "./frontend/assets")
	r.StaticFile("/app.js", "./frontend/app.js")
	r.StaticFile("/styles.css", "./frontend/styles.css")
	r.GET("/", func(c *gin.Context) {
		c.File("./frontend/index.html")
	})
	r.NoRoute(func(c *gin.Context) {
		c.File("./frontend/index.html")
	})

	b.router = r
}

// openFile launches a finished download in its default application.
func openFile(path string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("file missing: %w", err)
	}
	if runtime.GOOS != "windows" {
		return fmt.Errorf("open file unsupported on this platform")
	}
	cmd := exec.Command("cmd", "/c", "start", "", path)
	hideConsole(cmd)
	return cmd.Start()
}

// revealFile opens Explorer with the file selected.
func revealFile(path string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("file missing: %w", err)
	}
	if runtime.GOOS != "windows" {
		return fmt.Errorf("reveal unsupported on this platform")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	cmd := exec.Command("explorer", "/select,\""+strings.TrimSpace(abs)+"\"")
	return cmd.Start()
}
