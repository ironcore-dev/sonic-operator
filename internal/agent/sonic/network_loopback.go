// SPDX-License-Identifier: Apache-2.0

package sonic

import (
	"context"

	"github.com/vishvananda/netlink"
)

// intfmgr publishes INTF_TABLE even when its kernel address command fails.
// Verify actual addresses independently, over netlink; operstate UNKNOWN is
// normal for dummy loopbacks and is not a readiness failure. Additional
// unowned addresses survive. An address counts when it has scope global and
// is neither tentative nor failed duplicate address detection.
func loopbackKernelAddresses(ctx context.Context, link netlink.Link, addresses []string) (bool, error) {
	actual, err := kernelAddressesOf(ctx, link, netlink.FAMILY_ALL)
	if err != nil {
		return false, err
	}
	found := map[string]bool{}
	for _, a := range actual {
		if a.Global && !a.Tentative && !a.DADFailed {
			found[a.Prefix.String()] = true
		}
	}
	for _, address := range addresses {
		if !found[address] {
			return false, nil
		}
	}
	return true, ctx.Err()
}
