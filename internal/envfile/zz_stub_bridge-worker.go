package envfile

// Vars are the variables of one file, in file order.
type Vars struct{ pairs [][2]string }

// Pairs are the name and value pairs, in file order.
func (v Vars) Pairs() [][2]string { return v.pairs }

// Names are the names, in file order.
func (v Vars) Names() []string { panic("not ported: bridge-worker") }

// Contains reports whether name is set.
func (v Vars) Contains(name string) bool { panic("not ported: bridge-worker") }

// String names the variables and hides their values.
func (v Vars) String() string { panic("not ported: bridge-worker") }

// Parse reads the text of a file.
func Parse(text string) (Vars, error) { panic("not ported: bridge-worker") }

// Read reads a file, which must not be readable by others.
func Read(path string) (Vars, error) { panic("not ported: bridge-worker") }
