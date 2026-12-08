//go:build !darwin

package inventory

import "os"

// uncached does nothing where reading the start of a file is not known to fetch more than was asked for.
func uncached(*os.File) {}
