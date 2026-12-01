package web

import "embed"

// Assets embeds the vanilla HTML5/CSS/JS Web Remote UI directly into the Go binary.
//
//go:embed index.html styles.css app.js
var Assets embed.FS
