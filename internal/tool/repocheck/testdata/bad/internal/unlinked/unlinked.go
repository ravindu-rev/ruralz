package unlinked

// No binary links this package, as no one links a test kit: this is no finding.
func Start(f func()) { go f() }
