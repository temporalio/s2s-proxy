package syswf

// batch is a batch operation. Its workflow ID is whatever job ID the caller
// chose, so it can only be told by how it started, which is not always known.
// Until its payloads get a policy of their own they are sealed whole, as an
// ordinary workflow's are.
type batch struct{}

func (batch) Name() string { return "batch" }

func (batch) Match(info ExecutionInfo) bool {
	return matchesRun(info, "",
		kind{"temporal-sys-batch-workflow", "TemporalBatcher"},
		kind{"temporal-sys-batch-workflow", "TemporalAdminBatcher"},
		kind{"temporal-sys-batch-workflow-protobuf", "TemporalBatcher"},
		kind{"temporal-sys-batch-workflow-protobuf", "TemporalAdminBatcher"})
}

func (batch) Payload(p Payload) error { return sealWhole(p) }
