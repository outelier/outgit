package txn

import (
	"runtime"
	"testing"
)

// parallelLeaseTest opts a test that closes and then reopens the journal lease
// into parallel execution only on Windows.
//
// On Unix, flock owns the lock through the open file description and fork
// duplicates that description until the child execs. A concurrently started Git
// subprocess can therefore keep a just-closed lease alive for a moment, which is
// why those tests stay sequential on Unix. lockx creates the Windows lease with
// CreateFile and a nil SECURITY_ATTRIBUTES, so the handle cannot be inherited,
// and Go starts children with an explicit PROC_THREAD_ATTRIBUTE_HANDLE_LIST, so
// no Git child can observe the lease. Reopening after Close in the owning
// process is therefore independent of concurrent child creation.
func parallelLeaseTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Parallel()
	}
}
