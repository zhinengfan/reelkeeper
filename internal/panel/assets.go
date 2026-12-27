package panel

import (
	"embed"
	"io/fs"
)

//go:embed static/index.html static/panel.css static/app.js static/editor.js static/drive.js static/report.js static/reel.svg
var files embed.FS

// Assets returns the setup page and its local resources at the web root.
func Assets() fs.FS {
	root, err := fs.Sub(files, "static")
	if err != nil {
		panic(err)
	}
	return root
}
