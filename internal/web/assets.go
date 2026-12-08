package web

import "embed"

// Assets are the favicons and fonts, byte for byte the files the Rust build includes.
//
//go:embed assets/favicon.svg assets/favicon.ico assets/fonts/geist.woff2 assets/fonts/jetbrains-mono.woff2
var Assets embed.FS
