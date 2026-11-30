package install

// Signature is the platform-independent shape; on Linux there is nothing that
// plays the part macOS code signing does for a locally installed binary, so
// this reports nothing rather than inventing a guarantee.
type Signature struct {
	Valid       bool
	Authority   string
	AdHoc       bool
	DeveloperID bool
}

func (s Signature) Describe() string { return "" }

func checkSignature(string) (Signature, error) { return Signature{}, nil }

// helperPolicy has nothing to judge on Linux, for the reason given above.
func helperPolicy(_ Signature, err error, _ string, _ bool) error { return err }
