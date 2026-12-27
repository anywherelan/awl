//go:build !windows

package embeds

// PrepareWintun is a no-op outside Windows.
func PrepareWintun() (release func(), err error) {
	return func() {}, nil
}
