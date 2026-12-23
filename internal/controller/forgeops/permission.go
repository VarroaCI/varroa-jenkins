package forgeops

import (
	"context"
	"errors"
	"regexp"

	"github.com/varroaci/varroa-jenkins/internal/forge"
	"github.com/varroaci/varroa-jenkins/internal/forge/forgeapi"
	"github.com/varroaci/varroa-jenkins/internal/forgeurl"
)

// githubLoginPattern is the shape of a GitHub login in a pipeline re-run.
var githubLoginPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

// forgeLoginPattern is the shape of a user name on GitHub, Gitea, and Forgejo.
// Gitea and Forgejo permit a dot and an underscore, and a managed GitHub user
// holds an underscore. The check runs before the login reaches a forge URL. A bot
// login of GitHub ends with [bot], so it does not match.
var forgeLoginPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)

// Permission reports the repository permission of one forge user. It reads
// through the first tenant credential that can read the repository. A client that
// does not implement forge.PermissionReader answers forge_unsupported.
//
// A request of an agent task reads GitHub, Gitea, and Forgejo. Gitea and Forgejo
// answer this read only to a credential with administration access, so a 403 or a
// 404 moves to the next credential. When each credential gets one, the answer is
// permission_unreadable. Each other request reads GitHub only, with one
// credential and the narrower login pattern.
func (o *Ops) Permission(ctx context.Context, req forgeapi.PermissionRequest) forgeapi.PermissionReply {
	fail := func(err error) forgeapi.PermissionReply { return forgeapi.PermissionReply{Status: asStatus(err)} }
	if req.Tenant == "" {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "tenant is required"))
	}
	task := req.Source == forgeapi.SourceAgentTask && o.AgentTasks
	pattern := githubLoginPattern
	if task {
		pattern = forgeLoginPattern
	}
	if !pattern.MatchString(req.Login) {
		return fail(replyErr(forgeapi.CodeInvalidRequest, "login is not a forge user name"))
	}
	repo, err := forgeurl.NormalizeRepoURL(req.Repo)
	if err != nil {
		return fail(replyErr(forgeapi.CodeRepoURLInvalid, "%v", err))
	}
	creds, err := o.chooseCredential(ctx, req.Tenant, repo.Host)
	if err != nil {
		return fail(err)
	}
	fr := forge.Repo{Owner: repo.Owner, Name: repo.Name}
	w, err := o.pickReader(ctx, repo.Host, fr, creds)
	if err != nil {
		return fail(err)
	}
	if !task && w.Kind != forge.KindGitHub {
		return fail(replyErr(forgeapi.CodeForgeUnsupported, "forge %q cannot report a collaborator permission", w.Kind))
	}
	permission, err := collaboratorPermission(ctx, w, fr, req.Login)
	if task && permissionDenied(err) {
		cands, probe, cerr := o.probeCandidates(ctx, repo.Host, fr, creds, false)
		if cerr != nil {
			return fail(cerr)
		}
		for _, c := range cands {
			if c.CredentialID == w.CredentialID {
				continue
			}
			if permission, err = collaboratorPermission(ctx, c, fr, req.Login); !permissionDenied(err) {
				w = c
				break
			}
		}
		if permissionDenied(err) {
			// A credential whose probe failed was not asked. It can have the access.
			if probe.firstErr != nil {
				return fail(probe.refusal(false))
			}
			return fail(replyErr(forgeapi.CodePermissionUnreadable, "no credential may read the permission of a user on the repository"))
		}
	}
	var re *replyError
	if errors.As(err, &re) {
		return fail(err)
	}
	if err != nil {
		return fail(forgeFailure(err, w.CredentialID))
	}
	return forgeapi.PermissionReply{Status: forgeapi.Status{OK: true}, Permission: permission}
}

func collaboratorPermission(ctx context.Context, w writer, repo forge.Repo, login string) (string, error) {
	reader, ok := w.Client.(forge.PermissionReader)
	if !ok {
		return "", replyErr(forgeapi.CodeForgeUnsupported, "forge %q cannot report a collaborator permission", w.Kind)
	}
	return reader.CollaboratorPermission(ctx, repo, login)
}

// permissionDenied reports a definite refusal of the forge. A client maps the
// 404 of an unknown user to the permission none, which is no error.
func permissionDenied(err error) bool {
	return errors.Is(err, forge.ErrForbidden) || errors.Is(err, forge.ErrNotFound)
}
