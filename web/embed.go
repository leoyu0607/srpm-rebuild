// Package web 以 embed 打包前端靜態檔。
package web

import "embed"

// FS 是前端靜態檔。
//
//go:embed index.html app.js style.css
var FS embed.FS
