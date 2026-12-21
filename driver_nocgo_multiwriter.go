//go:build !cgo && (windows || darwin || linux) && (amd64 || arm64)

package main

import (
	_ "github.com/litesql/sqlite-multiwriter/ccgo"
)
