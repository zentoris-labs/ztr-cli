//go:build !unix

package catalog

// openNoFollow is zero where the platform has no O_NOFOLLOW; readSchemaFile's identity check against
// the path still refuses a symlink swapped in after the directory was listed.
const openNoFollow = 0
