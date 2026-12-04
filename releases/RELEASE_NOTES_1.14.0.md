# WebFile 1.14.0

## Changes

- Enable **Generate video thumbnails in the background** under **Settings → Thumbnails** to prepare previews across all configured roots your account can access. The setting is off by default. WebFile generates one background preview at a time at low CPU priority and gives browsing requests first pick of the queue.
- Updated backend and frontend dependencies, including the Vite build toolchain and Monaco editor.
- Monaco now uses the patched DOMPurify version shared by WebFile’s Markdown preview. [Security advisory](https://github.com/advisories/GHSA-hrxw-jjj6-2g2j)
- Fixed the archive password dialog moving focus away from the password field when retrying in WebKit.

## Deployment

Upgrading from 1.13.1 requires no configuration changes. Refresh open browser tabs after upgrading. The package targets Linux AMD64. Video previews use FFmpeg and ffprobe. Background generation uses the Linux `nice` command.

[Full changelog](https://github.com/ahjephson/webfile/compare/1.13.1...1.14.0)
