package tls

import (
	"errors"
	"sync/atomic"
)

// winRootStore names a Windows ROOT store that legacy cleanup inspects and
// cleans: the current user's own (.Default physical store, which holds what was
// added to it, not the machine's roots its view takes in), or the machine's
// (LocalMachine\Root), which only an elevated run may change.
//
// Current Keploy versions never add a CA to either store.
type winRootStore int

const (
	userRootStore winRootStore = iota
	machineRootStore
)

func (s winRootStore) String() string {
	if s == machineRootStore {
		return `the machine's Windows ROOT store (LocalMachine\Root)`
	}
	return "the current user's Windows ROOT store"
}

// errRemovalDeclined is a removal from the user's ROOT store the user
// refused: they answered No to Windows' dialog asking whether to remove the
// root.
var errRemovalDeclined = errors.New("the user answered No to Windows' prompt to remove the certificate")

// errRemovalNoPrompt is a removal from the user's ROOT store in a session
// with no desktop for Windows' prompt to remove a root.
var errRemovalNoPrompt = errors.New("this session has no desktop for Windows' prompt to remove the certificate")

// errNoWindowsStore is a Windows store call off Windows
// (ca_winstore_other.go).
var errNoWindowsStore = errors.New("there is no Windows certificate store on this platform")

// declinedRecordName is the marker file older Keploy versions wrote under
// %LOCALAPPDATA%\Keploy\ca when the user answered No to Windows' trust prompt.
// Retained so legacy cleanup and `keploy ca clean` remove it along with ca.key
// and ca.crt.
const declinedRecordName = "trust-declined"

// Windows store and process-token seams used by legacy cleanup
// (ca_winstore_windows.go); unit tests swap them.
var (
	tokenElevatedFn   = tokenElevated
	rootStoreCertsFn  = rootStoreCerts
	rootStoreDeleteFn = rootStoreDelete
)

// untrustedStore is UntrustedStoreWhy's answer.
var untrustedStore atomic.Pointer[string]

func noteUntrustedStore(why string) { untrustedStore.Store(&why) }

// UntrustedStoreWhy is why a client that reads only the Windows trust store
// rejects keploy's certificate in this run, with the step that fixes it; ""
// when unset or off Windows.
func UntrustedStoreWhy() string {
	if p := untrustedStore.Load(); p != nil {
		return *p
	}
	return ""
}
