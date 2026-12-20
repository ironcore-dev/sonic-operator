// SPDX-License-Identifier: Apache-2.0

package errors

import (
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// IsSwitchletRefusal reports whether err, also wrapped, is the refusal of a
// state-changing request by an agent that runs as switchlet.
func IsSwitchletRefusal(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), SwitchletRefusalMessage)
}
