package cli

// ErrRealAccountHome is the panic value of a test Env that would resolve the
// OS account's home: there live the person's real hepos sign-ins, which a
// test must never read, refresh, replace or delete.
const ErrRealAccountHome = "a test reached the OS account home; give its cli.Env an AccountHome in a temporary directory"

// The test binary never resolves the real account home: any Env without an
// AccountHome fails loudly, before a command can touch a real sign-in.
func init() {
	osAccountHome = func() string { panic(ErrRealAccountHome) }
}
