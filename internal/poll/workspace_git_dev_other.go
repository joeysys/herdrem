//go:build !unix

package poll

import "os"

func fileDeviceID(_ os.FileInfo) (uint64, bool) {
	return 0, false
}
