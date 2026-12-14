package api

import (
	"context"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/auth"
	"github.com/varroaci/varroa-jenkins/internal/recordstore"
)

// jobDefinitionRun answers the run that gives the job detail its
// Jenkinsfile commit and script path. A job with no branch inventory row
// reads its own last run. A branch container (a multibranch job or a
// repository project of an organization folder) builds nothing itself, so
// it reads containerDefinitionRun. A failed read answers nil: the row then
// shows the repository with no link.
func (s *Server) jobDefinitionRun(
	ctx context.Context, claims *auth.Claims, ref TenantRef, lastRun *recordstore.Run,
	project recordstore.JobBranchProject, hasBranches bool,
) *recordstore.Run {
	if !hasBranches {
		return lastRun
	}
	run, err := s.containerDefinitionRun(ctx, claims, ref, project)
	if err != nil {
		s.deps.Logger.Warn("container definition run read failed", "jobPath", project.JobPath, "error", err)
		return nil
	}
	return run
}

// containerDefinitionRun answers the definition run of a branch container
// from its inventory heads. The newest run of the primary head (the
// default branch) wins. Without one, the newest run of any branch head
// wins. A head counts only when it is a live branch below the container
// and the caller may read its job. A change request or a tag head never
// counts, because its commit need not be on a branch of the repository.
// One LatestRunsForJobs read serves every head.
func (s *Server) containerDefinitionRun(ctx context.Context, claims *auth.Claims, ref TenantRef, project recordstore.JobBranchProject) (*recordstore.Run, error) {
	grants, granted := s.deps.Authorizer.tenantGrants(claims, ref.Tenant, ref.Folder)
	if !granted {
		return nil, nil
	}
	var paths []string
	primary := ""
	for _, head := range project.Heads {
		switch head.Kind {
		case "changeRequest", "tag", "repository":
			continue
		}
		if head.Orphaned || !strings.HasPrefix(head.JobPath, project.JobPath+"/") {
			continue
		}
		if !grantsAllow(grants, ref.Folder, head.JobPath, "read") {
			continue
		}
		paths = append(paths, head.JobPath)
		if head.Primary {
			primary = head.JobPath
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	fence, _ := s.deps.Authorizer.runFence(grants, ref.Tenant, "read")
	runs, err := s.deps.RecordStore.LatestRunsForJobs(ctx, ref.Cluster, ref.Tenant, paths, fence)
	if err != nil {
		return nil, err
	}
	return pickDefinitionRun(runs, primary), nil
}

// pickDefinitionRun answers the run of the primary job path when it has
// one, else the newest run of runs. It orders runs as the record store
// does: the newest created_at first, then the greater run id. It answers
// nil for an empty map.
func pickDefinitionRun(runs map[string]recordstore.Run, primary string) *recordstore.Run {
	if run, ok := runs[primary]; ok && primary != "" {
		return &run
	}
	var newest *recordstore.Run
	for _, run := range runs {
		if newest == nil || run.CreatedAt.After(newest.CreatedAt) ||
			(run.CreatedAt.Equal(newest.CreatedAt) && run.RunID > newest.RunID) {
			candidate := run
			newest = &candidate
		}
	}
	return newest
}
