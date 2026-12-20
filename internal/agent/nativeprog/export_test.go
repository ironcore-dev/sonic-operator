// SPDX-License-Identifier: Apache-2.0

package nativeprog

// SetHostDirCheckedHook sets a function NewHostUnits calls after it has
// checked the directory and before it reads or changes it, and returns a
// function that removes it. Tests use it to swap the directory in between.
func SetHostDirCheckedHook(f func()) func() {
	hostDirChecked = f
	return func() { hostDirChecked = nil }
}
