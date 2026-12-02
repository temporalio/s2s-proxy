package syswf

import "go.temporal.io/server/common/worker_versioning"

// workerDeployment is the deployment workflow and the version workflow, whose
// ID prefix extends the deployment's. Their payloads are left as they are.
type workerDeployment struct{}

func (workerDeployment) Name() string { return "worker deployment" }

func (workerDeployment) Match(info ExecutionInfo) bool {
	return matchesRun(info, worker_versioning.WorkerDeploymentWorkflowIDPrefix,
		kind{"temporal-sys-worker-deployment-workflow", "TemporalWorkerDeployment"},
		kind{"temporal-sys-worker-deployment-version-workflow", "TemporalWorkerDeployment"})
}

func (workerDeployment) Payload(p Payload) error { return leaveAsIs(p) }
