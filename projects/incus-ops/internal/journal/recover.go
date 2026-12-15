package journal

// Binding returns the durable controller/server/source identity for this journal.
func (j *Journal) Binding() Binding { return j.binding }
