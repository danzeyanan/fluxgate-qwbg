package web

import "embed"

// Assets bundles the zero-external-dependency FluxGate telemetry console into the Go binary.
//
//go:embed index.html app.css app.js
var Assets embed.FS
