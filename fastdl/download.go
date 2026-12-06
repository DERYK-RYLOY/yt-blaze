package fastdl

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lrstanley/go-ytdlp"
)

// DownloadRequest is the API request for starting a download.
// Container/Quality/Audio map 1:1 to the UI buttons.
type DownloadRequest struct {
	URL         string   `json:"url"`
	Output      string   `json:"output,omitempty"`
	Container   string   `json:"container,omitempty"` // mp4 | webm | mkv | raw
	Quality     string   `json:"quality,omitempty"`   // 4k | 1080p | 720p | 480p | 360p
	AudioOnly   bool     `json:"audio_only,omitempty"`
	Audio       string   `json:"audio,omitempty"` // mp3 | m4a | opus | aac (audio-only mode)
	Subtitles   []string `json:"subtitles,omitempty"`
	Connections int      `json:"connections,omitempty"` // optional per-download override
}

// DownloadInfo is the live state of one download, sent to the UI.
type DownloadInfo struct {
	ID         string    `json:"id"`
	URL        string    `json:"url"`
	Title      string    `json:"title"`
	Thumb      string    `json:"thumb,omitempty"`
	Uploader   string    `json:"uploader,omitempty"`
	DurationS  float64   `json:"duration_s,omitempty"`
	Status     string    `json:"status"`   // pending | resolving | queued | downloading | merging | finished | failed | cancelled
	Progress   float64   `json:"progress"` // 0-100 across all parts
	Speed      string    `json:"speed"`    // human string, e.g. "14.2 MB/s"
	SpeedBps   int64     `json:"speed_bps"`
	ETA        string    `json:"eta"`
	TotalBytes int64     `json:"total_bytes"`
	DoneBytes  int64     `json:"done_bytes"`
	FilePath   string    `json:"file_path,omitempty"`
	Error      string    `json:"error,omitempty"`
	Engine     string    `json:"engine"` // "aria2" | "native"
	Container  string    `json:"container,omitempty"`
	Quality    string    `json:"quality,omitempty"`
	AudioOnly  bool      `json:"audio_only,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
}

// IsActive reports whether the download still occupies a queue slot.
func (d *DownloadInfo) IsActive() bool {
	switch d.Status {
	case "pending", "resolving", "queued", "downloading", "merging":
		return true
	}
	return false
}

const keepDownloads = 60

// DownloadManager tracks all downloads and drives the engines.
type DownloadManager struct {
	mu        sync.RWMutex
	downloads map[string]*DownloadInfo
	requests  map[string]*DownloadRequest
	cancelFns map[string]context.CancelFunc
	config    *Config
	aria2     *aria2Daemon
	history   *History
	settings  func() Settings
	sem       chan struct{}

	// onUpdate is called (with the lock released) on every state change.
	onUpdate func(*DownloadInfo)
}

func NewDownloadManager(cfg *Config, aria2 *aria2Daemon, history *History, settingsFn func() Settings) *DownloadManager {
	if settingsFn == nil {
		settingsFn = func() Settings { return DefaultSettings() }
	}
	s := settingsFn()
	return &DownloadManager{
		downloads: make(map[string]*DownloadInfo),
		requests:  make(map[string]*DownloadRequest),
		cancelFns: make(map[string]context.CancelFunc),
		config:    cfg,
		aria2:     aria2,
		history:   history,
		settings:  settingsFn,
		sem:       make(chan struct{}, s.MaxParallel),
	}
}

// ApplySettings rebuilds the queue gate after the parallel limit changes.
// Running downloads keep the semaphore they started with and release into
// it as they finish; new downloads use the new gate.
func (dm *DownloadManager) ApplySettings() {
	s := dm.settings()
	dm.mu.Lock()
	dm.sem = make(chan struct{}, s.MaxParallel)
	dm.mu.Unlock()
}

func generateID() string {
	return fmt.Sprintf("dl-%d", time.Now().UnixNano())
}

// StartDownload resolves and starts downloading. It returns immediately.
func (dm *DownloadManager) StartDownload(req *DownloadRequest) (*DownloadInfo, error) {
	if strings.TrimSpace(req.URL) == "" {
		return nil, fmt.Errorf("url is required")
	}

	out := req.Output
	if out == "" {
		out = dm.settings().OutputDir
	}
	if out == "" {
		out = dm.config.OutputDir
	}
	if err := os.MkdirAll(out, 0755); err != nil {
		return nil, fmt.Errorf("cannot create output dir: %w", err)
	}

	container := req.Container
	if container == "" {
		container = ContainerMP4
	}

	id := generateID()
	info := &DownloadInfo{
		ID:        id,
		URL:       req.URL,
		Status:    "pending",
		Container: container,
		Quality:   req.Quality,
		AudioOnly: req.AudioOnly,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	reqCopy := *req
	reqCopy.Output = out
	reqCopy.Container = container

	ctx, cancel := context.WithCancel(context.Background())

	dm.mu.Lock()
	dm.downloads[id] = info
	dm.requests[id] = &reqCopy
	dm.cancelFns[id] = cancel
	dm.mu.Unlock()

	go dm.run(ctx, id, &reqCopy)

	snapshot := *info
	return &snapshot, nil
}

// Retry restarts a finished or failed download with its original settings.
func (dm *DownloadManager) Retry(id string) (*DownloadInfo, error) {
	dm.mu.RLock()
	req, ok := dm.requests[id]
	dm.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("download not found: %s", id)
	}
	clone := *req
	return dm.StartDownload(&clone)
}

// update applies fn under lock and notifies listeners.
func (dm *DownloadManager) update(id string, fn func(*DownloadInfo)) {
	dm.mu.Lock()
	info, ok := dm.downloads[id]
	if !ok {
		dm.mu.Unlock()
		return
	}
	fn(info)
	info.UpdatedAt = time.Now()
	snapshot := *info
	cb := dm.onUpdate
	dm.mu.Unlock()
	if cb != nil {
		cb(&snapshot)
	}
}

// run is the full pipeline: resolve → queue → download (aria2 or native) →
// merge → done.
func (dm *DownloadManager) run(ctx context.Context, id string, req *DownloadRequest) {
	finish := func(status, errMsg string) {
		var finalPath string
		var size int64
		dm.update(id, func(i *DownloadInfo) {
			i.Status = status
			i.FinishedAt = time.Now()
			if errMsg != "" {
				i.Error = errMsg
			}
			switch status {
			case "finished":
				i.Progress = 100
				i.Speed = ""
				i.SpeedBps = 0
				i.ETA = "done"
				finalPath = i.FilePath
			case "cancelled":
				i.Speed = ""
				i.SpeedBps = 0
				if i.Error == "" {
					i.Error = "cancelled"
				}
			}
		})

		if status == "finished" && dm.history != nil {
			entry := HistoryEntry{
				ID:        id,
				URL:       req.URL,
				Container: req.Container,
				AudioOnly: req.AudioOnly,
				Path:      finalPath,
				At:        time.Now(),
			}
			dm.mu.RLock()
			if info, ok := dm.downloads[id]; ok {
				entry.Title = info.Title
				entry.Thumb = info.Thumb
			}
			dm.mu.RUnlock()
			if finalPath != "" {
				if fi, err := os.Stat(finalPath); err == nil {
					size = fi.Size()
				}
			}
			entry.SizeBytes = size
			dm.history.Add(entry)
		}

		dm.mu.Lock()
		if cancel, ok := dm.cancelFns[id]; ok {
			cancel()
			delete(dm.cancelFns, id)
		}
		dm.mu.Unlock()
		dm.prune()
	}

	// 1. Resolve (metadata is cached after the estimate pass).
	dm.update(id, func(i *DownloadInfo) { i.Status = "resolving" })
	media, err := Resolve(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			finish("cancelled", "")
		} else {
			finish("failed", err.Error())
		}
		return
	}
	dm.update(id, func(i *DownloadInfo) {
		i.Title = media.Title
		i.Thumb = media.Thumb
		i.Uploader = media.Uploader
		i.DurationS = media.Duration
	})

	container := req.Container
	if container == "" {
		container = ContainerMP4
	}

	// 2. Wait for a free slot in the parallel-download queue.
	dm.mu.RLock()
	sem := dm.sem
	dm.mu.RUnlock()
	if sem != nil {
		dm.update(id, func(i *DownloadInfo) { i.Status = "queued" })
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-ctx.Done():
			finish("cancelled", "")
			return
		}
	}
	if ctx.Err() != nil {
		finish("cancelled", "")
		return
	}

	// 3. Download.
	var videoPath, audioPath string

	if dm.aria2 != nil && !media.NeedsNative {
		dm.update(id, func(i *DownloadInfo) { i.Engine = "aria2" })
		videoPath, audioPath, err = dm.downloadAria2(ctx, id, req, media)
	} else {
		dm.update(id, func(i *DownloadInfo) { i.Engine = "native" })
		videoPath, audioPath, err = dm.downloadNative(ctx, id, req, media)
	}

	if err != nil {
		if ctx.Err() != nil {
			finish("cancelled", "")
		} else {
			finish("failed", err.Error())
		}
		return
	}
	if ctx.Err() != nil {
		finish("cancelled", "")
		return
	}

	// 4. Merge / convert.
	dm.update(id, func(i *DownloadInfo) { i.Status = "merging" })
	finalPath, err := dm.merge(ctx, req, container, media, videoPath, audioPath)
	if err != nil {
		finish("failed", "merge failed: "+err.Error())
		return
	}

	dm.update(id, func(i *DownloadInfo) { i.FilePath = finalPath })
	finish("finished", "")
}

// prune keeps the in-memory download list bounded by dropping the oldest
// terminal entries once the cap is exceeded.
func (dm *DownloadManager) prune() {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	if len(dm.downloads) <= keepDownloads {
		return
	}
	type victim struct {
		id string
		at time.Time
	}
	var victims []victim
	for id, d := range dm.downloads {
		if !d.IsActive() {
			victims = append(victims, victim{id: id, at: d.UpdatedAt})
		}
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].at.Before(victims[j].at) })
	for _, v := range victims {
		if len(dm.downloads) <= keepDownloads {
			break
		}
		delete(dm.downloads, v.id)
		delete(dm.requests, v.id)
		delete(dm.cancelFns, v.id)
	}
}

// downloadAria2 fetches streams through the aria2 RPC daemon with live progress.
func (dm *DownloadManager) downloadAria2(ctx context.Context, id string, req *DownloadRequest, media *resolvedMedia) (string, string, error) {
	out := req.Output
	var wg sync.WaitGroup
	var vErr, aErr error

	track := newPartTracker(dm, id)
	stem := filenameStem(media)

	connections := clampConnections(dm.settings().Connections)
	if req.Connections > 0 {
		connections = clampConnections(req.Connections)
	}
	connOpts := map[string]string{
		"max-connection-per-server": strconv.Itoa(connections),
		"split":                     strconv.Itoa(connections),
	}

	// total expected bytes for progress math (approximate when unknown)
	var vTotal, aTotal int64
	if media.Video != nil {
		vTotal = media.Video.expectedBytes()
	}
	if media.Audio != nil {
		aTotal = media.Audio.expectedBytes()
	}
	track.setTotals(vTotal, aTotal)

	if media.Video != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts := map[string]string{
				"dir":    out,
				"out":    stem + "-video." + media.Video.Ext,
				"header": joinHeaders(media.Video.Headers),
			}
			for k, v := range connOpts {
				opts[k] = v
			}
			gid, err := dm.aria2.client.AddURI(ctx, media.Video.URL, opts)
			if err != nil {
				vErr = err
				return
			}
			if err := dm.aria2.waitGID(ctx, gid, func(st *Status) {
				track.setPart(0, st)
			}); err != nil {
				vErr = err
				return
			}
		}()
	}

	if media.Audio != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts := map[string]string{
				"dir":    out,
				"out":    stem + "-audio." + media.Audio.Ext,
				"header": joinHeaders(media.Audio.Headers),
			}
			for k, v := range connOpts {
				opts[k] = v
			}
			gid, err := dm.aria2.client.AddURI(ctx, media.Audio.URL, opts)
			if err != nil {
				aErr = err
				return
			}
			if err := dm.aria2.waitGID(ctx, gid, func(st *Status) {
				track.setPart(1, st)
			}); err != nil {
				aErr = err
				return
			}
		}()
	}

	wg.Wait()
	if vErr != nil {
		return "", "", vErr
	}
	if aErr != nil {
		return "", "", aErr
	}

	videoPath, audioPath := "", ""
	if media.Video != nil {
		videoPath = filepath.Join(out, stem+"-video."+media.Video.Ext)
	}
	if media.Audio != nil {
		audioPath = filepath.Join(out, stem+"-audio."+media.Audio.Ext)
	}
	// Safety guard: a direct URL must never yield an HLS playlist. If it
	// did (extender/redirect edge cases), reject so the caller can fall
	// back to the native engine instead of handing garbage to ffmpeg.
	if p := looksLikePlaylist(videoPath); p != "" {
		return "", "", fmt.Errorf("received streaming manifest instead of media file (%s)", p)
	}
	if p := looksLikePlaylist(audioPath); p != "" {
		return "", "", fmt.Errorf("received streaming manifest instead of media file (%s)", p)
	}
	return videoPath, audioPath, nil
}

// looksLikePlaylist returns non-empty if the file is an HLS/DASH manifest.
func looksLikePlaylist(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 8)
	n, _ := f.Read(buf)
	if n >= 7 && string(buf[:7]) == "#EXTM3U" {
		return path
	}
	return ""
}

// waitGID polls a gid until complete, invoking onTick with live status.
func (d *aria2Daemon) waitGID(ctx context.Context, gid string, onTick func(*Status)) error {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		st, err := d.client.TellStatus(ctx, gid)
		if err != nil {
			return err
		}
		if onTick != nil {
			onTick(st)
		}
		switch st.Status {
		case "complete":
			return nil
		case "error":
			return fmt.Errorf("aria2 error: %s", st.ErrorMessage)
		case "removed":
			return fmt.Errorf("download removed")
		}
		select {
		case <-ctx.Done():
			_ = d.client.Remove(context.Background(), gid)
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// partTracker merges per-part aria2 status into one progress/speed for the UI.
type partTracker struct {
	dm    *DownloadManager
	id    string
	mu    sync.Mutex
	vTot  int64
	aTot  int64
	vDone int64
	aDone int64
	vSpd  int64
	aSpd  int64
}

func newPartTracker(dm *DownloadManager, id string) *partTracker {
	return &partTracker{dm: dm, id: id}
}

func (p *partTracker) setTotals(v, a int64) {
	p.mu.Lock()
	p.vTot, p.aTot = v, a
	p.mu.Unlock()
}

func (p *partTracker) setPart(idx int, st *Status) {
	vd, _ := strconv.ParseInt(st.CompletedLength, 10, 64)
	vt, _ := strconv.ParseInt(st.TotalLength, 10, 64)
	spd, _ := strconv.ParseInt(st.DownloadSpeed, 10, 64)

	p.mu.Lock()
	if idx == 0 {
		p.vDone = vd
		if vt > 0 {
			p.vTot = vt
		}
		p.vSpd = spd
	} else {
		p.aDone = vd
		if vt > 0 {
			p.aTot = vt
		}
		p.aSpd = spd
	}
	total := p.vTot + p.aTot
	done := p.vDone + p.aDone
	speed := p.vSpd + p.aSpd
	p.mu.Unlock()

	var prog float64
	if total > 0 {
		prog = float64(done) / float64(total) * 100
	}
	p.dm.update(p.id, func(i *DownloadInfo) {
		i.Status = "downloading"
		i.Progress = prog
		i.TotalBytes = total
		i.DoneBytes = done
		i.SpeedBps = speed
		i.Speed = humanSpeed(speed)
		i.ETA = humanETA(total-done, speed)
	})
}

// downloadNative is the fallback: let yt-dlp download with aria2c as its
// external downloader (or its own engine), parsing --newline progress.
func (dm *DownloadManager) downloadNative(ctx context.Context, id string, req *DownloadRequest, media *resolvedMedia) (string, string, error) {
	dl := withJS(ytdlp.New().Newline().Continue())

	stem := filenameStem(media)
	// stem already carries " [video-id]" — no second id suffix.
	template := filepath.Join(req.Output, stem+".%(ext)s")
	dl.Output(template)

	container := req.Container
	if container == "" {
		container = ContainerMP4
	}

	if req.AudioOnly {
		dl.Format("bestaudio/best")
		dl.ExtractAudio()
		af := req.Audio
		if af == "" {
			af = AudioMP3
		}
		dl.AudioFormat(af)
		if af == AudioMP3 {
			dl.AudioQuality("320K")
		}
	} else {
		dl.Format(bestFormatSelector(req, container))
		if container != ContainerRaw {
			dl.MergeOutputFormat(container)
		}
	}

	connections := clampConnections(dm.settings().Connections)
	if req.Connections > 0 {
		connections = clampConnections(req.Connections)
	}

	if dm.config.Aria2cPath != "" {
		dl.Downloader("aria2c")
		dl.DownloaderArgs(fmt.Sprintf("--max-connection-per-server=%d --split=%d --min-split-size=1M --enable-http-pipelining --retry-wait=3 --max-tries=10", connections, connections))
	}
	if dm.config.FfmpegPath != "" {
		dl.FFmpegLocation(filepath.Dir(dm.config.FfmpegPath))
	}

	cmd := dl.BuildCommand(ctx, req.URL)
	hideConsole(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", err
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		return "", "", err
	}

	// yt-dlp --newline progress looks like:
	//   [download]  12.3% of  120.05MiB at    3.20MiB/s ETA 00:34
	//   [download] 100% of  120.05MiB in 00:39 at 3.05MiB/s
	progRe := regexp.MustCompile(`\[download\]\s+([\d.]+)%\s+of\s+~?\s*([\d.]+)\s*(\w+)(?:\s+at\s+([\d.]+)\s*(\w+/s))?`)
	destRe := regexp.MustCompile(`^\[download\]\s+Destination:\s*(.+)$`)

	var destName string
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if m := destRe.FindStringSubmatch(line); m != nil {
			destName = filepath.Base(strings.TrimSpace(m[1]))
			continue
		}
		m := progRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		pct, _ := strconv.ParseFloat(m[1], 64)
		total := parseBytes(m[2], m[3])
		var speed int64
		speedText := ""
		if m[4] != "" {
			speed = parseSpeed(m[4], m[5])
			speedText = m[4] + " " + m[5]
		}
		dm.update(id, func(i *DownloadInfo) {
			i.Status = "downloading"
			i.Progress = pct
			i.TotalBytes = total
			i.DoneBytes = int64(float64(total) * pct / 100)
			i.SpeedBps = speed
			i.Speed = speedText
			if destName != "" {
				i.ETA = humanETA(total-i.DoneBytes, speed)
			}
		})
	}

	waitErr := cmd.Wait()
	if waitErr != nil {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		return "", "", fmt.Errorf("yt-dlp: %v: %s", waitErr, truncate(stderrBuf.String(), 400))
	}

	// Find the produced file(s) with our stem.
	videoPath, audioPath := findOutputs(req.Output, stem, media)
	if videoPath == "" && audioPath == "" {
		return "", "", fmt.Errorf("output file not found for %s", stem)
	}
	return videoPath, audioPath, nil
}

// bestFormatSelector builds yt-dlp -f for the native engine.
func bestFormatSelector(req *DownloadRequest, container string) string {
	capH := QualityToHeight[strings.ToLower(req.Quality)]
	heightFilter := ""
	if capH > 0 {
		heightFilter = fmt.Sprintf("[height<=%d]", int(capH))
	}
	switch container {
	case ContainerMP4:
		return fmt.Sprintf("bestvideo%s[ext=mp4]+bestaudio[ext=m4a]/bestvideo%s+bestaudio/best%s", heightFilter, heightFilter, heightFilter)
	case ContainerWEBM:
		return fmt.Sprintf("bestvideo%s[ext=webm]+bestaudio[ext=webm]/bestvideo%s+bestaudio/best%s", heightFilter, heightFilter, heightFilter)
	default:
		return fmt.Sprintf("bestvideo%s+bestaudio/best%s", heightFilter, heightFilter)
	}
}

// findOutputs locates files produced by the native engine for our stem.
func findOutputs(dir, stem string, media *resolvedMedia) (string, string) {
	var videoPath, audioPath string
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", ""
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, stem) {
			continue
		}
		lower := strings.ToLower(name)
		switch {
		case strings.Contains(lower, "-video."):
			videoPath = filepath.Join(dir, name)
		case strings.Contains(lower, "-audio."):
			audioPath = filepath.Join(dir, name)
		default:
			if videoPath == "" {
				videoPath = filepath.Join(dir, name)
			}
		}
	}
	return videoPath, audioPath
}

// merge runs ffmpeg: remux/convert per the container and audio buttons.
func (dm *DownloadManager) merge(ctx context.Context, req *DownloadRequest, container string, media *resolvedMedia, videoPath, audioPath string) (string, error) {
	out := req.Output
	stem := filenameStem(media)

	// Audio-only: yt-dlp native may already have produced the target format;
	// only run ffmpeg when a real conversion is needed.
	if req.AudioOnly {
		if audioPath == "" {
			audioPath = videoPath // progressive file or already-extracted audio
		}
		if audioPath == "" {
			return "", fmt.Errorf("no audio file to convert")
		}
		af := req.Audio
		if af == "" {
			af = AudioMP3
		}
		dst := filepath.Join(out, stem+"."+af)
		if strings.EqualFold(filepath.Ext(audioPath), "."+af) {
			if !samePath(audioPath, dst) {
				if err := os.Rename(audioPath, dst); err != nil {
					// Rename can fail when the destination exists; re-encode
					// only as a fallback so a finished file is never lost.
					if cerr := dm.ffmpegConvertAudio(ctx, audioPath, dst, af); cerr != nil {
						return "", cerr
					}
					cleanup(audioPath)
				}
			}
			return dst, nil
		}
		if err := dm.ffmpegConvertAudio(ctx, audioPath, dst, af); err != nil {
			return "", err
		}
		cleanup(audioPath)
		return dst, nil
	}

	// Single progressive file: nothing to merge. If the chosen container
	// differs from the stream's real extension, remux it instead of
	// mislabeling the file.
	if audioPath == "" || samePath(audioPath, videoPath) {
		srcExt := strings.TrimPrefix(strings.ToLower(filepath.Ext(videoPath)), ".")
		ext := container
		if container == ContainerRaw || srcExt == "" {
			ext = srcExt
		}
		if ext == "" {
			ext = srcExt
		}
		dst := filepath.Join(out, stem+"."+ext)
		if ext == srcExt {
			if samePath(videoPath, dst) {
				return dst, nil
			}
			if err := os.Rename(videoPath, dst); err != nil {
				return "", err
			}
			return dst, nil
		}
		if err := dm.ffmpegRemux(ctx, videoPath, dst); err != nil {
			// Codecs incompatible with the container: keep the original
			// file rather than shipping a corrupt extension.
			fallback := filepath.Join(out, stem+"."+srcExt)
			if err := os.Rename(videoPath, fallback); err != nil {
				return "", err
			}
			return fallback, nil
		}
		cleanup(videoPath)
		return dst, nil
	}

	// Two streams: remux (copy, no re-encode) into the container.
	ext := container
	if container == ContainerRaw {
		ext = "mkv" // mkv accepts any codec for raw preservation
	}
	dst := filepath.Join(out, stem+"."+ext)
	if err := dm.ffmpegMerge(ctx, videoPath, audioPath, dst, ext); err != nil {
		return "", err
	}
	cleanup(videoPath)
	cleanup(audioPath)
	return dst, nil
}

func (dm *DownloadManager) ffmpegMerge(ctx context.Context, videoPath, audioPath, dst, ext string) error {
	ff := dm.config.FfmpegPath
	if ff == "" {
		return fmt.Errorf("ffmpeg is required to merge separate video+audio streams")
	}
	args := []string{"-y", "-i", videoPath, "-i", audioPath, "-c", "copy"}
	if ext == "mp4" {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, dst)
	cmd := exec.CommandContext(ctx, ff, args...)
	hideConsole(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %v: %s", err, truncate(string(out), 400))
	}
	return nil
}

// ffmpegRemux changes the container without re-encoding.
func (dm *DownloadManager) ffmpegRemux(ctx context.Context, src, dst string) error {
	ff := dm.config.FfmpegPath
	if ff == "" {
		return fmt.Errorf("ffmpeg is required to change the container")
	}
	args := []string{"-y", "-i", src, "-c", "copy"}
	if strings.EqualFold(filepath.Ext(dst), ".mp4") {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, dst)
	cmd := exec.CommandContext(ctx, ff, args...)
	hideConsole(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg remux: %v: %s", err, truncate(string(out), 400))
	}
	return nil
}

func (dm *DownloadManager) ffmpegConvertAudio(ctx context.Context, src, dst, target string) error {
	ff := dm.config.FfmpegPath
	if ff == "" {
		return fmt.Errorf("ffmpeg required for audio conversion but not installed")
	}
	args := []string{"-y", "-i", src, "-vn"}
	switch target {
	case AudioMP3:
		args = append(args, "-c:a", "libmp3lame", "-b:a", "320k")
	case AudioM4A, AudioAAC:
		args = append(args, "-c:a", "aac", "-b:a", "256k")
	case AudioOPUS:
		args = append(args, "-c:a", "libopus", "-b:a", "160k")
	}
	args = append(args, dst)
	cmd := exec.CommandContext(ctx, ff, args...)
	hideConsole(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg audio: %v: %s", err, truncate(string(out), 400))
	}
	return nil
}

// GetDownload returns a snapshot of one download.
func (dm *DownloadManager) GetDownload(id string) (*DownloadInfo, bool) {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	info, ok := dm.downloads[id]
	if !ok {
		return nil, false
	}
	snap := *info
	return &snap, true
}

// ListDownloads returns snapshots of all downloads, newest first.
func (dm *DownloadManager) ListDownloads() []*DownloadInfo {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	out := make([]*DownloadInfo, 0, len(dm.downloads))
	for _, info := range dm.downloads {
		snap := *info
		out = append(out, &snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// ActiveSpeedBps sums live speed across active downloads (for the speedometer).
func (dm *DownloadManager) ActiveSpeedBps() int64 {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	var sum int64
	for _, info := range dm.downloads {
		if info.Status == "downloading" {
			sum += info.SpeedBps
		}
	}
	return sum
}

// ActiveCount returns how many downloads occupy the queue right now.
func (dm *DownloadManager) ActiveCount() int {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	n := 0
	for _, info := range dm.downloads {
		if info.IsActive() {
			n++
		}
	}
	return n
}

// Dismiss removes a terminal download from the visible list.
func (dm *DownloadManager) Dismiss(id string) error {
	dm.mu.Lock()
	defer dm.mu.Unlock()
	info, ok := dm.downloads[id]
	if !ok {
		return fmt.Errorf("download not found: %s", id)
	}
	if info.IsActive() {
		return fmt.Errorf("download still active")
	}
	delete(dm.downloads, id)
	delete(dm.requests, id)
	delete(dm.cancelFns, id)
	return nil
}

// CancelDownload cancels a running download and kills its engine work.
func (dm *DownloadManager) CancelDownload(id string) error {
	dm.mu.Lock()
	info, ok := dm.downloads[id]
	if !ok {
		dm.mu.Unlock()
		return fmt.Errorf("download not found: %s", id)
	}
	if !info.IsActive() {
		dm.mu.Unlock()
		return nil
	}
	cancel, hasCancel := dm.cancelFns[id]
	dm.mu.Unlock()

	if hasCancel {
		cancel() // context cancellation kills yt-dlp and tells aria2 to remove
	}

	dm.update(id, func(i *DownloadInfo) {
		i.Status = "cancelled"
		i.FinishedAt = time.Now()
		i.Speed = ""
		i.SpeedBps = 0
		if i.Error == "" {
			i.Error = "cancelled"
		}
	})
	dm.prune()
	return nil
}

// --- helpers ---

var unsafeName = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]`)

// filenameStem builds a safe, deterministic file stem: "Title [ID]".
func filenameStem(media *resolvedMedia) string {
	title := media.Title
	if title == "" {
		title = media.ID
	}
	title = unsafeName.ReplaceAllString(title, "")
	title = strings.TrimSpace(title)
	if title == "" {
		title = "video"
	}
	if len(title) > 120 {
		title = strings.ToValidUTF8(title[:120], "")
	}
	return title + " [" + media.ID + "]"
}

func (s *resolvedStream) expectedBytes() int64 {
	return 0 // aria2 reports real totals on first tick
}

func humanSpeed(bps int64) string {
	if bps <= 0 {
		return "—"
	}
	units := []string{"B/s", "KB/s", "MB/s", "GB/s"}
	v := float64(bps)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func humanETA(remaining int64, bps int64) string {
	if remaining <= 0 || bps <= 0 {
		return "—"
	}
	secs := remaining / bps
	if secs > 3600*24 {
		return ">1 day"
	}
	h := secs / 3600
	m := (secs % 3600) / 60
	s := secs % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// unitPow maps yt-dlp's size units (case-insensitive) to byte counts.
var unitPow = map[string]float64{
	"b":   1,
	"kb":  1024,
	"mb":  1024 * 1024,
	"gb":  1024 * 1024 * 1024,
	"kib": 1024,
	"mib": 1024 * 1024,
	"gib": 1024 * 1024 * 1024,
	"tib": 1024 * 1024 * 1024 * 1024,
}

// parseSpeed converts yt-dlp's "14.2" + "MiB/s" into bytes per second.
func parseSpeed(val, unit string) int64 {
	v, err := strconv.ParseFloat(val, 64)
	if err != nil {
		return 0
	}
	u := strings.ToLower(strings.TrimSpace(unit))
	u = strings.TrimSuffix(u, "/s")
	pow, ok := unitPow[u]
	if !ok {
		pow = 1
	}
	return int64(v * pow)
}

// parseBytes converts a size ("120.05", "MiB") to bytes.
func parseBytes(val, unit string) int64 {
	v, err := strconv.ParseFloat(val, 64)
	if err != nil {
		return 0
	}
	pow, ok := unitPow[strings.ToLower(strings.TrimSpace(unit))]
	if !ok {
		pow = 1
	}
	return int64(v * pow)
}

// joinHeaders joins aria2 "header" option values with newlines (aria2's
// documented multi-value format for RPC).
func joinHeaders(h map[string]string) string {
	if len(h) == 0 {
		return ""
	}
	parts := make([]string, 0, len(h))
	for k, v := range h {
		parts = append(parts, k+": "+v)
	}
	return strings.Join(parts, "\n")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func cleanup(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}
