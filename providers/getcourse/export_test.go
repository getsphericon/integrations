package getcourse

import (
	"net/http"
	"time"

	"github.com/getsphericon/integrations"
)

// A Setting replaces what New chooses.
type Setting func(*Adapter)

// DownloadTime is the time given to a download.
func DownloadTime(d time.Duration) Setting { return func(a *Adapter) { a.download = d } }

// Look chooses the calls that ask after a slow export.
func Look(look func() bool) Setting { return func(a *Adapter) { a.look = look } }

func NewWith(client *http.Client, settings ...Setting) integrations.Provider {
	adapter := newAdapter(client)
	for _, set := range settings {
		set(adapter)
	}
	return adapter.provider()
}
