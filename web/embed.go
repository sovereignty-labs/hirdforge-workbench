// Package web embeds the built web/ shell so cmd/workbench-server serves it
// from a single binary. Task 2.0 ships a placeholder dist/; Task 2.4 replaces
// it with the Vite build (outDir "dist"), keeping the embed path stable.
package web

import "embed"

//go:embed dist/*
var Dist embed.FS
