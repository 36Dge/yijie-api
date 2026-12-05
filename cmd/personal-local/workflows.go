package main

import (
	"net/http"

	"github.com/36Dge/yijie-api/internal/modules/workflows/interfaces/editorassets"
)

// The account app only serves reviewed, immutable editor files. All edits live
// in the current browser frame; there is no workflow engine or write handler.
func mountWorkflowShowcase(mux *http.ServeMux, directory, manifestSHA string) error {
	bundle, err := editorassets.Load(directory, manifestSHA)
	if err != nil {
		return err
	}
	mux.Handle("/editor/", bundle)
	return nil
}
