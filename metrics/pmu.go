package metrics

// EventAvail says whether one hardware event could be opened for the run,
// and why not when it could not.
type EventAvail struct {
	Name    string
	Present bool
	Reason  string
}
