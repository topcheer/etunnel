// Package assets embeds the public brand files the landing page references
// (hero loop, social preview card, icon, logo) so the etunneld binary ships
// the whole website: HTML, copy and static assets are one deployable artifact.
// Before this, assets/ was copied to the server by hand and drifted - the
// favicon redirected to an icon.svg that was never uploaded (#38 follow-up).
//
// Only the five top-level files are embedded; assets/hero-video/ is the
// HyperFrames source project for the hero loop, not served.
package assets

import "embed"

// Files holds the embedded brand assets at their top-level names
// ("icon.svg", "og-image.png", ...). Serve via http.FS(Files).
//
//go:embed icon.svg logo.svg og-image.png hero-loop.mp4 hero-loop.webm
var Files embed.FS
