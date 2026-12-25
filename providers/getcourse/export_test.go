package getcourse

import "time"

// SetDownloadTime and SetLook replace the time given to a download and the choice of the calls that
// ask after a slow export.
func (a *Adapter) SetDownloadTime(d time.Duration) { a.download = d }

func (a *Adapter) SetLook(look func() bool) { a.look = look }
