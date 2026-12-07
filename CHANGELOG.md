# Changelog

All notable changes to YT Blaze are documented here.
This project follows [Semantic Versioning](https://semver.org/) and
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [2.1.0] — 2026-12-07

The glasshouse release: the desktop interface is rebuilt from the ground up.

### Added
- Frosted-glass application window with a layered, depth-lit surface
- Ambient wallpaper: drifting indigo / steel / ember light over a masked grid and film grain
- Floating icon rail for home, queue, history, downloads folder and settings
- Two-column hero stage with artwork, tagline and capability tags
- Branded NSIS installer: custom welcome artwork, header art, dark theme,
  license page and launch-on-finish

### Changed
- Selection states (format, quality, audio, mode) now use tinted glass with
  accent edges instead of flat fills
- Higher-contrast secondary text and brighter brand marks
- Window vignette, stronger top-edge highlight and deeper drop shadow
- Hero artwork trimmed to its real bounds and re-scaled for the stage
- Empty library and queue states restyled as dashed glass panels

### Fixed
- Residual scrollbar thumb appearing beside the composer
- Pixel kicker wrapping into the hero title on narrow widths

## [2.0.0] — 2026-12-06

The advanced release.

### Added
- Parallel download queue with per-item cancel, retry, open and reveal
- Persisted settings: output folder, connections, simultaneous downloads, accent
- History view with thumbnails, sizes and one-click reuse
- Background metadata cache for instant size estimates
- Settings modal, toasts and clipboard watch

### Changed
- Rebuilt UI with a preview stage and live per-card speed / ETA

## [1.4.0] — 2026-10-24

The 16× parallel release.

### Added
- aria2-driven segmented downloads with up to 16 connections per file
- yt-dlp stream resolution and FFmpeg stream-copy merging

[2.1.0]: https://github.com/DERYK-RYLOY/yt-blaze/compare/v2.0.0...v2.1.0
[2.0.0]: https://github.com/DERYK-RYLOY/yt-blaze/compare/v1.4.0...v2.0.0
[1.4.0]: https://github.com/DERYK-RYLOY/yt-blaze/releases/tag/v1.4.0
