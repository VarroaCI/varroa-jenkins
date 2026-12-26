package bundle

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"gopkg.in/yaml.v3"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	"github.com/varroaci/varroa-jenkins/internal/oci"
)

// Variables holds resolved bundle variables.
type Variables map[string]string

// ResolvedBundle holds the result of bundle resolution (fully resolved).
type ResolvedBundle struct {
	JenkinsYAML string
	PluginsYAML string
	ItemsYAML   string
	RbacYAML    string
	Variables   Variables
}

// MaterializedBundle holds the result of materializing a bundle from git.
// Content retains unresolved ${var} placeholders. Variables are the raw
// values loaded from variable files (NOT including varroa_* family).
type MaterializedBundle struct {
	JenkinsYAML string
	PluginsYAML string
	ItemsYAML   string
	RbacYAML    string
	Variables   Variables // from variable files only, not including varroa_*

	// RawPluginsYAML is plugins.yaml as composed, captured before any
	// variable substitution. PluginsYAML may be mutated in place by
	// ResolveVars; this field never is.
	RawPluginsYAML string

	// Dir is the resolved bundle directory under the clone or extraction
	// directory. The caller owns that directory and removes it; Dir is valid
	// only until then.
	Dir string

	// CommitSHA is the commit that Materialize checked out. It is empty for
	// MaterializeOCI, which has no commit.
	CommitSHA string

	// CellCloudCredentials are a cell's SYSTEM-scope tenant-cloud
	// credentials (design D8, D11). The caller that builds the desired-
	// state command injects them into JcascYaml itself. No code path
	// that writes a ConfigMap from MaterializedBundle reads this field,
	// so a secret value carried here never enters a ConfigMap.
	CellCloudCredentials []CellCloudCredential

	// DroppedItemKeys lists the top-level keys of each item manifest that
	// the composer does not keep. It goes into the content ConfigMap under
	// DroppedItemKeysConfigMapKey. It is never part of the resolved hash.
	DroppedItemKeys []DroppedItemKey

	// PipelineTemplatesYAML holds the templates the bundle's
	// pipeline-template inputs carry, in input order. It is never subject
	// to ResolveVars: a template body holds its own ${...} text that is
	// not a catalog variable.
	PipelineTemplatesYAML string

	// CellTemplateFragments holds one placed tenant's pipeline-templates.yaml
	// content per entry, for a cell. No entry is ever subject to
	// ResolveVars, like PipelineTemplatesYAML. The caller merges each
	// fragment into the final jenkins.yaml after the resolve step.
	CellTemplateFragments []CellTemplateFragment

	// CellFolderCredentials holds each placed tenant's projected folder
	// credentials, for a cell. A value comes from a tenant Secret, not from
	// bundle content, so no entry is ever subject to ResolveVars or to the
	// unresolved-variable check. The caller adds each entry to ItemsYAML
	// after both steps. No code path that writes a ConfigMap reads this
	// field.
	CellFolderCredentials []CellFolderCredentials

	// CellTenants holds the placed tenants that the cell content was built
	// from. The caller that builds the desired-state command uses this list
	// and reads no Tenant again. The ConfigMap write path does not read it.
	CellTenants []*v1alpha1.Tenant

	// CellDrainingTenants names the placed tenants whose folder the cell
	// content leaves out, because each one moves to another cell. The
	// ConfigMap write path does not read it.
	CellDrainingTenants []string

	// CellSameIDUndecided is true when a tenant Secret has the id of a declared
	// credential and the plugin of the cell is not known yet. The content then
	// holds the Secret, and only a sender of a desired state reads this field.
	CellSameIDUndecided bool

	// CellPoolLibraryCredentials holds the SYSTEM-scope git credentials of a
	// cell's pool libraries, in the shape the Jenkins credentials domain
	// expects. A value comes from a pool Secret. The caller that builds the
	// desired-state command injects them into JcascYaml itself. No code path
	// that writes a ConfigMap from MaterializedBundle reads this field.
	CellPoolLibraryCredentials []any

	// CellPoolMail holds the unclassified keys of a cell's pool mail
	// setting. The mailer value carries the SMTP password. Only the
	// desired-state command builder reads this field. No code path that
	// writes a ConfigMap from MaterializedBundle reads it.
	CellPoolMail map[string]any
}

// CellFolderCredentials is the projected credentials of one tenant folder.
// Folder is the name of the tenant's top-level folder item.
type CellFolderCredentials struct {
	Folder  string
	Entries []items.FolderCredentialEntry
}

// CellTemplateFragment is one placed tenant's pipeline-templates.yaml
// content, and the folder the operator stamps on every entry it carries. A
// tenant document has no folder field of its own. The operator is the only
// writer of folder.
type CellTemplateFragment struct {
	Folder        string
	TemplatesYAML string
}

// CellCloudCredential is one SYSTEM-scope secret-text credential a cell
// injects for one tenant's kubernetes cloud (design D11).
type CellCloudCredential struct {
	ID     string
	Secret string
}

// Resolver orchestrates git clone → validate → variable resolution.
type Resolver struct {
	cloner           *GitCloner
	cloneCache       *CloneCache
	validator        *Validator
	workDir          string
	oidcIssuer       string
	oidcClientID     string
	oidcClientSecret string
	oidcUserClaim    string
	oidcGroupClaim   string
	localIssuer      string
	// cloneDuration is nil on a Resolver that NewResolver did not build.
	cloneDuration metric.Float64Histogram
	Logger        *slog.Logger
}

// UseCloneCache sets an optional clone cache. When set, Materialize uses the
// cache instead of direct clones. Nil (or unset) means cache is disabled.
func (r *Resolver) UseCloneCache(c *CloneCache) { r.cloneCache = c }

// Cloner returns the GitCloner used by this resolver.
func (r *Resolver) Cloner() *GitCloner { return r.cloner }

// NewResolver creates a new Resolver. It creates the clone-duration
// histogram on the "varroa-operator" meter of mp. When the histogram cannot
// be created, NewResolver logs a warning and the Resolver records no
// clone duration.
func NewResolver(mp metric.MeterProvider, workDir string) *Resolver {
	cloneDuration, err := mp.Meter("varroa-operator").Float64Histogram("varroa.bundle.clone.duration",
		metric.WithUnit("s"),
	)
	if err != nil {
		slog.Warn("failed to create bundle clone duration histogram", "error", err)
		cloneDuration = nil
	}
	return &Resolver{
		cloner:        NewGitCloner(),
		validator:     NewValidator(),
		workDir:       workDir,
		cloneDuration: cloneDuration,
	}
}

// OIDCIssuer returns the configured OIDC issuer, or "".
func (r *Resolver) OIDCIssuer() string { return r.oidcIssuer }

// OIDCClientID returns the configured OIDC client ID, or "".
func (r *Resolver) OIDCClientID() string { return r.oidcClientID }

// OIDCClientSecret returns the configured OIDC client secret, or "".
func (r *Resolver) OIDCClientSecret() string { return r.oidcClientSecret }

// OIDCUserClaim returns the configured OIDC user claim (CSV), or "".
func (r *Resolver) OIDCUserClaim() string { return r.oidcUserClaim }

// OIDCGroupClaim returns the configured OIDC group claim (may be empty if unset).
func (r *Resolver) OIDCGroupClaim() string { return r.oidcGroupClaim }

// LocalIssuer returns the issuer of local account sessions, or "" when no
// local account signs in. A controller checks each session of this issuer
// with the BFF.
func (r *Resolver) LocalIssuer() string { return r.localIssuer }

// SetLocalIssuer sets the issuer of local account sessions: the BFF URL in
// local mode and with local accounts beside OIDC.
func (r *Resolver) SetLocalIssuer(issuer string) { r.localIssuer = issuer }

// SetOIDCClaims configures the OIDC claim names.
func (r *Resolver) SetOIDCClaims(userClaim, groupClaim string) {
	r.oidcUserClaim = userClaim
	r.oidcGroupClaim = groupClaim
}

// LoginURL derives the Varroa login URL from the redirect URL by stripping
// the /callback suffix and appending /login.
func (r *Resolver) LoginURL(redirectURL string) string {
	if redirectURL == "" {
		return ""
	}
	return strings.TrimSuffix(redirectURL, "/callback") + "/login"
}

// SetOIDCConfig sets the OIDC configuration for auto-injected bundle variables.
func (r *Resolver) SetOIDCConfig(issuer, clientID, clientSecret string) {
	r.oidcIssuer = issuer
	r.oidcClientID = clientID
	r.oidcClientSecret = clientSecret
}

// Materialize clones a bundle repo, validates it against the manifest, merges
// content, and loads variables — but does NOT inject varroa_* variables or
// resolve ${var} placeholders. The returned MaterializedBundle retains
// unresolved ${var} references so it can be reused across controllers.
// auth may be nil for public repositories. An error that carries errInputFault
// comes from the fetch, not from the content.
func (r *Resolver) Materialize(ctx context.Context, repoURL, path, revision string, cloneDir string, auth *GitAuth) (*MaterializedBundle, error) {
	if repoURL == "" {
		return nil, fmt.Errorf("repoURL is required")
	}
	if path == "" {
		return nil, fmt.Errorf("bundle path is required")
	}

	if r.Logger != nil {
		r.Logger.Debug("materializing bundle", "ref", redactURL(repoURL), "path", path, "revision", revision)
	}

	// Clean any previous clone before creating the directory.
	if err := os.RemoveAll(cloneDir); err != nil {
		return nil, inputFault(fmt.Errorf("clean clone dir: %w", err))
	}
	if err := os.MkdirAll(cloneDir, 0755); err != nil {
		return nil, inputFault(fmt.Errorf("create clone dir: %w", err))
	}

	if r.Logger != nil {
		r.Logger.Info("cloning repo", "url", redactURL(repoURL))
	}
	var sha string
	if err := func() error {
		start := time.Now()
		_, span := otel.Tracer("varroa-operator").Start(ctx, "bundle.clone",
			trace.WithAttributes(attribute.String("ref", revision)),
		)
		defer span.End()
		var err error
		if r.cloneCache != nil {
			sha, _, err = r.cloneCache.Checkout(ctx, repoURL, revision, cloneDir, auth)
		} else {
			sha, err = r.cloner.Clone(ctx, repoURL, revision, cloneDir, auth)
		}
		duration := time.Since(start).Seconds()
		result := "success"
		if err != nil {
			result = "error"
		}
		if r.cloneDuration != nil {
			r.cloneDuration.Record(ctx, duration, metric.WithAttributes(
				attribute.String("result", result),
			))
		}
		return err
	}(); err != nil {
		if r.Logger != nil {
			r.Logger.Error("clone failed", "error", err, "url", redactURL(repoURL))
		}
		return nil, inputFault(fmt.Errorf("clone bundle repo: %w", err))
	}

	bundleDir, err := ResolveContainedPath(cloneDir, path)
	if err != nil {
		return nil, fmt.Errorf("bundle path %q: %w", path, err)
	}
	mat, err := r.materializeDir(bundleDir)
	if err != nil {
		return nil, err
	}
	mat.CommitSHA = sha
	return mat, nil
}

// materializeDir processes a bundle directory: parses the manifest, validates,
// merges JCasC, reads plugin/item/rbac files, and loads variable files. It is
// shared by Materialize (git clone) and MaterializeOCI (OCI pull).
func (r *Resolver) materializeDir(bundleDir string) (*MaterializedBundle, error) {
	manifest, err := ParseManifest(bundleDir)
	if err != nil {
		return nil, fmt.Errorf("invalid bundle manifest: %w", err)
	}

	validation := r.validator.Validate(bundleDir)
	if !validation.Valid {
		return nil, fmt.Errorf("bundle validation failed: %s", strings.Join(validation.Errors, "; "))
	}

	// Merge JCasC files
	mergeStrategy := manifest.JcascMergeStrategy
	if mergeStrategy == "" {
		mergeStrategy = "errorOnConflict"
	}
	jenkinsYAML, err := mergeJcasc(bundleDir, manifest.Jcasc, mergeStrategy)
	if err != nil {
		return nil, fmt.Errorf("merge jcasc: %w", err)
	}

	// Merge optional file groups
	pluginsYAML, err := readFiles(bundleDir, manifest.Plugins)
	if err != nil {
		return nil, fmt.Errorf("read plugins: %w", err)
	}
	itemsYAML, err := readFiles(bundleDir, manifest.Items)
	if err != nil {
		return nil, fmt.Errorf("read items: %w", err)
	}
	rbacYAML, err := readFiles(bundleDir, manifest.Rbac)
	if err != nil {
		return nil, fmt.Errorf("read rbac: %w", err)
	}

	// Load variables from all referenced variable files
	vars := make(Variables)
	for _, p := range manifest.Variables {
		data, err := os.ReadFile(filepath.Join(bundleDir, p))
		if err != nil {
			return nil, fmt.Errorf("read variables file %s: %w", p, err)
		}
		fileVars, err := parseVariablesFile(string(data))
		if err != nil {
			return nil, fmt.Errorf("variables file %s: %w", p, err)
		}
		maps.Copy(vars, fileVars)
	}

	return &MaterializedBundle{
		JenkinsYAML: jenkinsYAML,
		PluginsYAML: pluginsYAML,
		ItemsYAML:   itemsYAML,
		RbacYAML:    rbacYAML,
		Variables:   vars,
		Dir:         bundleDir,
	}, nil
}

// MaterializeOCI pulls an OCI artifact bundle, extracts its bundle layer into
// cloneDir, then materializes the result identically to Materialize. auth may
// be nil for public artifacts. It marks a failed fetch as Materialize does.
func (r *Resolver) MaterializeOCI(ctx context.Context, ref, path, cloneDir string, auth *OCIAuth) (*MaterializedBundle, error) {
	if ref == "" {
		return nil, fmt.Errorf("OCI ref is required")
	}
	// Path is optional per the CRD contract (omitempty): empty means the
	// artifact root. Normalize here so the containment check below (which
	// rejects the empty string via filepath.IsLocal) sees a valid local path.
	if path == "" {
		path = "."
	}

	if r.Logger != nil {
		r.Logger.Debug("materializing OCI bundle", "ref", ref, "path", path)
	}

	// Clean any previous content before creating the directory.
	if err := os.RemoveAll(cloneDir); err != nil {
		return nil, inputFault(fmt.Errorf("clean clone dir: %w", err))
	}
	if err := os.MkdirAll(cloneDir, 0755); err != nil {
		return nil, inputFault(fmt.Errorf("create clone dir: %w", err))
	}

	// Build a temp docker config.json for auth (if any).
	var configPath string
	var configDir string
	if auth != nil {
		var err error
		configPath, err = WriteDockerConfigJSON(auth)
		if err != nil {
			return nil, fmt.Errorf("prepare OCI auth: %w", err)
		}
		configDir = filepath.Dir(configPath)
		defer func() { _ = os.RemoveAll(configDir) }()
	}

	// Construct the registry store.
	store, err := oci.NewRegistryStore(ref, oci.RegistryOptions{
		CredentialConfigPath: configPath,
		Insecure:             false,
	})
	if err != nil {
		return nil, fmt.Errorf("create registry store for %q: %w", ref, err)
	}

	if r.Logger != nil {
		r.Logger.Info("pulling OCI artifact", "ref", ref)
	}

	// Pull the manifest.
	manifest, err := store.Pull(ctx, ref)
	if err != nil {
		return nil, inputFault(fmt.Errorf("pull OCI artifact %q: %w", ref, auth.RedactError(err)))
	}

	if len(manifest.Layers) == 0 {
		return nil, fmt.Errorf("OCI artifact %q has no layers", ref)
	}

	// Fetch the first (bundle) layer — expected to be a .tar.gz bundle snapshot.
	layer := manifest.Layers[0]
	rc, err := store.FetchBlob(ctx, layer.Digest)
	if err != nil {
		return nil, inputFault(fmt.Errorf("fetch bundle layer %q: %w", layer.Digest, auth.RedactError(err)))
	}
	defer func() { _ = rc.Close() }()

	// Untar + gunzip the bundle layer into cloneDir.
	if err := extractLayer(rc, cloneDir); err != nil {
		return nil, err
	}

	bundleDir, err := ResolveContainedPath(cloneDir, path)
	if err != nil {
		return nil, fmt.Errorf("bundle path %q: %w", path, err)
	}
	return r.materializeDir(bundleDir)
}

// untarGzip decompresses a gzipped tar stream into the given directory.
func untarGzip(r io.Reader, targetDir string) error {
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("create gzip reader: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar header: %w", err)
		}

		// Sanitize path: prevent path traversal via ".." entries.
		cleanPath := filepath.Join(targetDir, filepath.Clean(header.Name))
		if !strings.HasPrefix(cleanPath, filepath.Clean(targetDir)+string(os.PathSeparator)) {
			return fmt.Errorf("tar entry %q escapes target directory", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(cleanPath, 0755); err != nil {
				return fmt.Errorf("create dir %q: %w", cleanPath, err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(cleanPath), 0755); err != nil {
				return fmt.Errorf("create parent dir for %q: %w", cleanPath, err)
			}
			f, err := os.Create(cleanPath)
			if err != nil {
				return fmt.Errorf("create file %q: %w", cleanPath, err)
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return fmt.Errorf("write file %q: %w", cleanPath, err)
			}
			_ = f.Close()
			if header.Mode != 0 {
				_ = os.Chmod(cleanPath, os.FileMode(header.Mode))
			}
		case tar.TypeSymlink:
			// Symlinks — skip by default for safety; bundle dirs shouldn't need them.
		default:
			// Skip other types (hard links, devices, etc.) silently.
		}
	}
	return nil
}

// Resolve clones a bundle repo, validates it against the manifest, resolves
// variables, and returns the result. It calls Materialize internally and then
// injects varroa_* variables and resolves all ${var} placeholders.
func (r *Resolver) Resolve(repoURL, path, revision, controllerName, controllerNamespace string) (*ResolvedBundle, error) {
	cloneDir := filepath.Join(r.workDir, "bundles", controllerName)
	if err := os.RemoveAll(cloneDir); err != nil {
		return nil, fmt.Errorf("clean clone dir: %w", err)
	}

	mat, err := r.Materialize(context.Background(), repoURL, path, revision, cloneDir, nil)
	if err != nil {
		return nil, err
	}

	// Build complete variable set with varroa_* auto-vars (highest priority).
	vars := make(Variables)
	for k, v := range mat.Variables {
		vars[k] = v
	}
	vars["varroa_controller_name"] = controllerName
	vars["varroa_controller_namespace"] = controllerNamespace
	vars["varroa_controller_endpoint"] = fmt.Sprintf("http://%s-svc.%s.svc.cluster.local:8080", controllerName, controllerNamespace)
	if r.oidcIssuer != "" {
		vars["varroa_oidc_issuer"] = r.oidcIssuer
		vars["varroa_oidc_client_id"] = r.oidcClientID
	}

	// Resolve variables in all content
	return &ResolvedBundle{
		JenkinsYAML: ResolveVars(mat.JenkinsYAML, vars),
		PluginsYAML: ResolveVars(mat.PluginsYAML, vars),
		ItemsYAML:   ResolveVars(mat.ItemsYAML, vars),
		RbacYAML:    ResolveVars(mat.RbacYAML, vars),
		Variables:   vars,
	}, nil
}

// ResolveVars substitutes ${var} placeholders in content using the given
// variables map. It makes the one pass of VarsReplacer, so equal inputs always
// give an equal result.
func ResolveVars(content string, vars Variables) string {
	return VarsReplacer(vars).Replace(content)
}

// InjectedVariableNames are every ${var} name the control plane can auto-inject
// at controller resolve time (see internal/controller/controller_controller.go).
var InjectedVariableNames = []string{
	"varroa_controller_name", "varroa_controller_namespace", "varroa_controller_endpoint",
	"varroa_controller_external_url", "varroa_controller_path_prefix", "varroa_frontend_url",
	"varroa_oidc_issuer", "varroa_oidc_client_id", "varroa_login_url",
	"varroa_jenkins_agent_image",
}

// DroppedItemKeysConfigMapKey is the content ConfigMap key that holds the
// DroppedItemKey list of a composed bundle.
const DroppedItemKeysConfigMapKey = "dropped-item-keys.yaml"

// ResolvedHashConfigMapKey is the content ConfigMap key that holds the
// ComposeResult.ResolvedHash of the content beside it. A reader that decides
// on status.resolvedHash compares the two, because the content and the status
// are two writes.
const ResolvedHashConfigMapKey = "resolved-hash"

// ComposerRevisionConfigMapKey is the content ConfigMap key that holds the
// ComposerRevision of the compose that wrote the content.
const ComposerRevisionConfigMapKey = "composer-revision"

// ComposerRevision names the rules of Compose. Raise it with each change that
// gives another result for the same inputs, a new refusal included. Stored
// content of another revision then composes one time.
const ComposerRevision = "1"

// DroppedItemKey names one top-level key of an item manifest that the
// composer drops, and the source that declared it.
type DroppedItemKey struct {
	Source string `yaml:"source"`
	Key    string `yaml:"key"`
}

// MarshalDroppedItemKeys renders keys as the content ConfigMap value. It
// returns "" for an empty list.
func MarshalDroppedItemKeys(keys []DroppedItemKey) string {
	if len(keys) == 0 {
		return ""
	}
	out, _ := yaml.Marshal(keys)
	return string(out)
}

// ParseDroppedItemKeys reads a value that MarshalDroppedItemKeys wrote. A
// blank value gives nil.
func ParseDroppedItemKeys(content string) ([]DroppedItemKey, error) {
	if strings.TrimSpace(content) == "" {
		return nil, nil
	}
	var keys []DroppedItemKey
	if err := yaml.Unmarshal([]byte(content), &keys); err != nil {
		return nil, err
	}
	return keys, nil
}
