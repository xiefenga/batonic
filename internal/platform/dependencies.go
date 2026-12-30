package platform

// Dependency identifies an incoming blocker within the reader's host.
// External references are display-only and never used for further reads.
type Dependency struct {
	Number, ID int64
	External   bool
}

// ClosingChange is a native closing link in the bound repository.
type ClosingChange struct {
	Number int64
	Target string
	Merged bool
}
