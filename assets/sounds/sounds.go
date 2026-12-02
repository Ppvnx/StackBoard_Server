// Package soundassets is the nag sounds the client plays from its host: GET /sounds/<id>.wav
// (flutter_client/lib/ui/sounds.dart). The TypeScript host served them out of public/sounds.
package soundassets

import (
	"embed"
	"net/http"
)

//go:embed *.wav
var files embed.FS

// Register serves GET /sounds/<id>.wav.
func Register(mux *http.ServeMux) {
	mux.Handle("GET /sounds/", http.StripPrefix("/sounds/", http.FileServerFS(files)))
}
