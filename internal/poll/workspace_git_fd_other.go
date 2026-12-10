//go:build !linux

package poll

import (
	"errors"
	"os"
)

type namedFileFD struct {
	name string
	file *os.File
	real string
}

var errFDPinningUnsupported = errors.New("fd-pinned git probing requires linux /proc/self/fd")

func isErrNotDir(_ error) bool {
	return false
}

func isErrNotDirOrSymlink(_ error) bool {
	return false
}

func isOwnedByCurrentUserFD(_ *os.File) bool {
	return false
}

func fileDevIno(_ *os.File) (uint64, uint64, bool) {
	return 0, 0, false
}

func openDirNoBlock(_ string) (*os.File, error) {
	return nil, errFDPinningUnsupported
}

func openDirAtNoBlock(_ *os.File, _ string) (*os.File, bool, error) {
	return nil, false, errFDPinningUnsupported
}

func openSubpathDirAtNoBlock(_ *os.File, _ string) (*os.File, bool, error) {
	return nil, false, errFDPinningUnsupported
}

func openRegularAtNoBlock(_ *os.File, _ string, _ int64) (*os.File, bool, error) {
	return nil, false, errFDPinningUnsupported
}

func readRegularFileAt(_ *os.File, _ string, _ int64) ([]byte, bool, error) {
	return nil, false, errFDPinningUnsupported
}

func readGitHeadAt(_ *os.File, _ int64) ([]byte, error) {
	return nil, errFDPinningUnsupported
}

func readFileAtRelPathNoBlock(_ *os.File, _ string, _ int64) ([]byte, bool, error) {
	return nil, false, errFDPinningUnsupported
}

func copyReftableFilesFromDirFD(_ *os.File, _ string, _ int, _ int64) error {
	return errFDPinningUnsupported
}

type dirEntryMeta struct {
	name        string
	isDir       bool
	isTrackable bool
}

func readDirEntriesMetaAt(_ *os.File, _ int) ([]dirEntryMeta, error) {
	return nil, errFDPinningUnsupported
}

func openPackFilesAt(_ *os.File, _ string, _ int) ([]namedFileFD, error) {
	return nil, errFDPinningUnsupported
}
