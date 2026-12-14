// Package web embeds the single-page UI and the vendored noVNC console. The API
// layer reads these files from FS and never serves the source tree, so there is
// no traversal surface.
package web

import "embed"

//go:embed index.html app.js api.js chart.js ui.js style.css login.html novnc
var FS embed.FS
