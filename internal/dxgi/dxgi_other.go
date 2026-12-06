//go:build !windows

package dxgi

import (
	"errors"
	"image"
)

// Outputs is only for Windows.
func Outputs() ([]image.Rectangle, error) {
	return nil, errors.New("dxgi: only on Windows")
}
