//go:build unix

package catalog

import "syscall"

// openNoFollow makes opening a path fail when its last element is a symlink.
const openNoFollow = syscall.O_NOFOLLOW
