//go:build !unix

package fastzip

// symlinkMetadataPreserved reports whether extraction sets the permissions
// and times of symbolic links themselves.
const symlinkMetadataPreserved = false
