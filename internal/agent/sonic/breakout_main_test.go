// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"net"
	"os"
	"testing"
)

// TestMain initializes the process-wide resolver configuration, which the
// Redis test clients use, before any test runs. Done inside a synctest
// bubble instead, the first bubble would own it and the next bubble that
// touches it would fail ("send on synctest channel from outside bubble").
func TestMain(m *testing.M) {
	_, _ = net.LookupIP("localhost")
	os.Exit(m.Run())
}
