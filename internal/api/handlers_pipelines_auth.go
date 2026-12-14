package api

import (
	"time"

	"github.com/varroaci/varroa-jenkins/internal/auth"
)

// canReadPipeline reports whether claims may read ref's tenant, narrowed to
// jobPath when jobPath is not empty. It is the one call site the tenant
// page, the job page, the run list, the job test case history, the job
// search rows, and the list_runs MCP tool use. A nil Authorizer denies.
func (s *Server) canReadPipeline(claims *auth.Claims, ref TenantRef, jobPath string) bool {
	return s.deps.Authorizer.CanReadPipeline(claims, ref, jobPath)
}

// canWritePipeline reports whether claims may start, cancel, rerun, or
// answer an input of a build on ref's tenant at jobPath. It is the one
// call site the run request, cancel, rerun, the two input routes, the
// run_pipeline and cancel_run MCP tools, the two run input MCP tools, and
// the Run drawer control use. A nil Authorizer denies.
func (s *Server) canWritePipeline(claims *auth.Claims, ref TenantRef, jobPath string) bool {
	return s.deps.Authorizer.CanWritePipeline(claims, ref, jobPath)
}

// canReadRun reports whether claims may read one stored run, given the
// run row's own tenant, job_path, and created_at columns. It builds
// Authorizer's small value itself, so no caller passes a record-store row
// type or a TenantRef. It is the one call site the run record, the
// artifacts, tests and changes tabs, the artifact download, the log stream,
// the run: ticket, get_run, get_run_log, the run links, and the run search
// rows use. A nil Authorizer denies.
func (s *Server) canReadRun(claims *auth.Claims, tenant, jobPath string, createdAt time.Time) bool {
	return s.deps.Authorizer.CanReadRun(claims, RunTenantRow{Tenant: tenant, JobPath: jobPath, CreatedAt: createdAt})
}

// runReadFence answers the lower bound of created_at that a run list of
// tenant passes to the record store for claims. The zero time means no
// bound.
func (s *Server) runReadFence(claims *auth.Claims, tenant string) time.Time {
	return s.deps.Authorizer.runReadFence(claims, tenant)
}
