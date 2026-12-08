//go:build !unix

package config

import "os"

func preserveFileOwner(_ *os.File, _ os.FileInfo) {}
