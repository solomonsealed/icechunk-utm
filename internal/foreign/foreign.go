// Package foreign recognises repositories that hold the same grid in another
// program's format.
package foreign

import (
	"fmt"

	icechunk "github.com/solomonsealed/icechunk-go"
)

// Grid62 returns an error if Grid62 wrote the version that s reads.
func Grid62(s *icechunk.Session) error {
	attrs, err := s.Attributes("/")
	if err != nil {
		return nil // Grid62 always writes a root group.
	}
	if v, ok := attrs["grid62:version"]; ok {
		return fmt.Errorf("written by Grid62 (format %v), which has its own rules for reading", v)
	}
	return nil
}
