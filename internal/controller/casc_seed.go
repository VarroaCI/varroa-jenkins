package controller

import (
	"context"
	"fmt"
	"log/slog"
	"maps"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/bundle"
	mitev1 "github.com/varroaci/varroa-jenkins/internal/mite/proto/mitev1"
)

// The next-boot CASC seed is the per-controller ConfigMap that the casc-seed
// init container copies into the CASC directory at each pod start. Jenkins
// applies it during init, so a document that Jenkins refuses stops the boot.
// The seed must therefore never carry a document that a live reload refused.
const (
	cascSeedRealmKey  = "realm.yaml"
	cascSeedConfigKey = "config.yaml"
	cascSeedRBACKey   = "rbac.yaml"
)

// The documents of the last push, until the mite reports that
// Jenkins accepted them. casc-seed copies these keys too. JCasC reads only
// files with a YAML extension, so the names must have none.
const (
	cascPushedConfigKey = "pushed-config"
	cascPushedRBACKey   = "pushed-rbac"
)

// cascPushedDocs pairs each document of the seed with its pushed copy.
var cascPushedDocs = map[string]string{
	cascSeedConfigKey: cascPushedConfigKey,
	cascSeedRBACKey:   cascPushedRBACKey,
}

// cascSeedData answers the seed documents for a resolved bundle and an RBAC
// document. A nil bundle gives an empty config.yaml. An empty rbacYAML leaves
// rbac.yaml out. The config.yaml value never carries the credentials that
// buildDesiredStateCommand injects into a cell's JcascYaml.
func cascSeedData(resolved *bundle.MaterializedBundle, rbacYAML string) map[string]string {
	config := ""
	if resolved != nil {
		// Varroa owns authz and delivers it separately as rbac.yaml.
		config = injectProjectNamingStrategy(stripAuthorizationStrategy(resolved.JenkinsYAML))
	}
	data := map[string]string{
		cascSeedRealmKey:  generateRealmDocument(),
		cascSeedConfigKey: config,
	}
	if rbacYAML != "" {
		data[cascSeedRBACKey] = rbacYAML
	}
	return data
}

// cascSeedVerdict reads a mite result as a verdict on the seed documents of
// desired. ok is false when res gives no verdict: res is nil, res answers
// another desired state, or the mite applied nothing (a failed section with no
// error text, which the mite reports when Jenkins is not ready). On a verdict,
// refusal is nil when the live reload accepted every document of desired.
// Otherwise refusal holds the digest of each refused seed document.
func cascSeedVerdict(res *mitev1.DesiredStateResult, desired *mitev1.DesiredStateCommand, seed map[string]string) (refusal *v1alpha1.CascRefusal, ok bool) {
	if res == nil || desired == nil || res.AppliedHash == "" || res.AppliedHash != desired.DesiredStateHash {
		return nil, false
	}
	configFailed := desired.JcascYaml != "" && !res.ConfigSuccess
	rbacFailed := desired.RbacYaml != "" && !res.RbacSuccess
	configRefused := configFailed && res.ConfigError != ""
	rbacRefused := rbacFailed && res.RbacError != ""
	if !configRefused && !rbacRefused {
		if configFailed || rbacFailed {
			return nil, false
		}
		return nil, true
	}
	refusal = &v1alpha1.CascRefusal{}
	if configRefused {
		refusal.ConfigHash = sha256Hex([]byte(seed[cascSeedConfigKey]))
	}
	if rbacRefused {
		refusal.RBACHash = sha256Hex([]byte(seed[cascSeedRBACKey]))
	}
	return refusal, true
}

// cascSeedWithoutRefused answers the seed to write when refusal is set. A
// document of current whose digest matches a refused digest takes its value
// from existing, the seed that the ConfigMap holds now. When existing has no
// value for that document, the document is left out: a pod that boots without
// a document is better than a pod that cannot boot. Every other document,
// realm.yaml included, comes from current.
func cascSeedWithoutRefused(current, existing map[string]string, refusal *v1alpha1.CascRefusal) map[string]string {
	out := make(map[string]string, len(current))
	for k, v := range current {
		out[k] = v
	}
	if refusal == nil {
		return out
	}
	keep := func(key, refusedHash string) {
		v, present := out[key]
		if !present || refusedHash == "" || sha256Hex([]byte(v)) != refusedHash {
			return
		}
		if old, had := existing[key]; had {
			out[key] = old
			return
		}
		delete(out, key)
	}
	keep(cascSeedConfigKey, refusal.ConfigHash)
	keep(cascSeedRBACKey, refusal.RBACHash)
	return out
}

// podStartSource names the content that a pod start of one provisioning pass
// takes.
type podStartSource int

const (
	// podStartGated: the kept-content rule does not apply. The mode is
	// automatic with no rollout hold, the controller is a cell, or the pass
	// carries a reprovision request. The plugin gate decides the checksum
	// alone, and both ConfigMaps take the present content.
	podStartGated podStartSource = iota
	// podStartApproved: a change that waits for an approval, a rollout
	// pause, or an earlier wave stays out of the pod.
	podStartApproved
	// podStartPresent: the pass changes the Jenkins image, creates the
	// StatefulSet, or serves a controller that never connected, so the pod
	// takes the present content past the plugin gate.
	podStartPresent
)

// podStartSourceFor selects the content of a pod start. held is true while a
// rollout pause or an earlier wave holds the bundle version. A cell keeps no
// items on disk, so approved content alone cannot start it. A plugin set and
// a configuration of one Jenkins image are not tested on another one. The
// image stamp on the StatefulSet decides, so a pass that repeats after the
// StatefulSet write keeps the content that the first pass wrote.
func (r *Reconciler) podStartSourceFor(ctx context.Context, cr *v1alpha1.Controller, mode v1alpha1.ReconciliationMode, held bool) (podStartSource, error) {
	if (mode == v1alpha1.ReconciliationModeAutomatic && !held) || isCellController(cr) ||
		cr.Annotations[annotationForceReprovision] != "" {
		return podStartGated, nil
	}
	if cr.Status.FirstConnectedAt == nil {
		// No pod of this controller started yet, so nothing is approved. A
		// held plugin list would keep out the correction of a list that
		// does not install.
		return podStartPresent, nil
	}
	computed, live, err := r.client.GetStatefulSetImages(ctx, controllerPrefix(cr), cr.Namespace)
	if err != nil {
		return podStartGated, fmt.Errorf("read the images of the statefulset: %w", err)
	}
	desired, err := r.effectiveDesiredJenkinsImage(ctx, cr)
	if err != nil {
		return podStartGated, err
	}
	if appliedJenkinsImage(computed, live) != desired {
		return podStartPresent, nil
	}
	return podStartApproved, nil
}

// cascSeedApproved answers the seed for a pod start that keeps the approved
// content. config.yaml and rbac.yaml come from existing, and a document that
// existing does not hold is left out. realm.yaml comes from current, because
// Varroa owns it. When existing holds no config.yaml, there is nothing to
// keep, so the answer is current.
func cascSeedApproved(current, existing map[string]string) map[string]string {
	if _, ok := existing[cascSeedConfigKey]; !ok {
		return current
	}
	out := map[string]string{cascSeedRealmKey: current[cascSeedRealmKey]}
	for _, key := range []string{cascSeedConfigKey, cascSeedRBACKey} {
		if v, ok := existing[key]; ok {
			out[key] = v
		}
	}
	return out
}

// cascSeedPromoted moves each pushed document that Jenkins accepted into the
// seed. The mite stores a document only after Jenkins accepts it, and its
// snapshot carries the digest of the stored document. The digest therefore
// proves the acceptance also when the result of the push got lost. The answer
// is a copy, and changed reports whether it differs from existing.
func cascSeedPromoted(existing map[string]string, snapshot *mitev1.StateSnapshot) (seed map[string]string, changed bool) {
	seed = maps.Clone(existing)
	if snapshot == nil {
		return seed, false
	}
	accepted := map[string]string{cascSeedConfigKey: snapshot.ConfigHash, cascSeedRBACKey: snapshot.RbacHash}
	for key, pushedKey := range cascPushedDocs {
		if doc, ok := existing[pushedKey]; ok && sha256Hex([]byte(doc)) == accepted[key] {
			seed[key] = doc
			delete(seed, pushedKey)
			changed = true
		}
	}
	return seed, changed
}

// updatePushedSeed promotes the accepted documents of the last push in the
// seed ConfigMap. A non-nil pushed is a push that was just delivered, and its
// documents replace the earlier pushed ones. A document whose digest the
// snapshot already holds is not stored: another Jenkins image can have accepted
// it, so the digest proves nothing about this push. The push is stored in each
// mode, because a rollout hold that begins before the verdict keeps the seed of
// each mode. A cell stores nothing, because its command carries credential
// values. A fault is not fatal: the seed keeps its content.
func (r *Reconciler) updatePushedSeed(ctx context.Context, cr *v1alpha1.Controller, pushed *mitev1.DesiredStateCommand) {
	if isCellController(cr) {
		return
	}
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name)
	name := cascConfigMapName(controllerPrefix(cr))
	existing, err := r.client.GetConfigMap(ctx, name, cr.Namespace)
	if err != nil {
		logger.Warn("read CASC seed failed; the seed keeps its content", "error", err)
		return
	}
	snapshot := r.miteTransport.Snapshot(cr.Namespace, cr.Name)
	seed, changed := cascSeedPromoted(existing, snapshot)
	if pushed != nil {
		for _, pushedKey := range cascPushedDocs {
			delete(seed, pushedKey)
		}
		if snapshot != nil {
			if doc := pushed.JcascYaml; doc != "" && doc != seed[cascSeedConfigKey] && sha256Hex([]byte(doc)) != snapshot.ConfigHash {
				seed[cascPushedConfigKey] = doc
			}
			if doc := pushed.RbacYaml; doc != "" && doc != seed[cascSeedRBACKey] && sha256Hex([]byte(doc)) != snapshot.RbacHash {
				seed[cascPushedRBACKey] = doc
			}
		}
		changed = !maps.Equal(seed, existing)
	}
	if !changed {
		return
	}
	if err := r.client.CreateOrUpdateConfigMap(ctx, name, cr.Namespace, seed); err != nil {
		logger.Warn("failed to update CASC ConfigMap", "error", err)
	}
}

// restorePodStart puts the plugin list and the seed of before the pass back,
// when the pass changed them for another Jenkins image and then failed before
// it changed the StatefulSet. The old pod can restart, and the image change
// can be taken back. The image stamp decides, because a failed write can still
// reach the StatefulSet. A nil map stands for a ConfigMap that did not exist.
func (r *Reconciler) restorePodStart(ctx context.Context, cr *v1alpha1.Controller, mode v1alpha1.ReconciliationMode, held bool, plugins, seed map[string]string) {
	if ctx.Err() != nil {
		return // another replica can own the controller now
	}
	const failed = "the approved content was not put back after a failed image change"
	logger := r.Logger.With("controller", cr.Namespace+"/"+cr.Name)
	source, err := r.podStartSourceFor(ctx, cr, mode, held)
	if err != nil {
		logger.Error(failed, "error", err)
		return
	}
	if source != podStartPresent {
		return
	}
	pre := controllerPrefix(cr)
	for name, data := range map[string]map[string]string{pre + "-plugins": plugins, cascConfigMapName(pre): seed} {
		if len(data) == 0 {
			continue
		}
		if err := r.client.CreateOrUpdateConfigMap(ctx, name, cr.Namespace, data); err != nil {
			logger.Error(failed, "configMap", name, "error", err)
		}
	}
}

// advanceCascSeed moves the next-boot seed after a mite result for the
// desired state of this tick. An accepted result writes the seed of desired
// and clears status.cascRefusal. A refused result records the refused
// documents in status.cascRefusal and writes a seed that keeps the existing
// value of each refused document. The documents of a later push stay stored
// until their own verdict. A result that gives no verdict changes nothing. A
// seed write fault is not fatal: the result of the next push writes the seed
// again.
func (r *Reconciler) advanceCascSeed(ctx context.Context, cr *v1alpha1.Controller, resolved *bundle.MaterializedBundle,
	desired *mitev1.DesiredStateCommand, res *mitev1.DesiredStateResult, logger *slog.Logger) {
	seed := cascSeedData(resolved, desired.RbacYaml)
	refusal, ok := cascSeedVerdict(res, desired, seed)
	if !ok {
		return
	}
	cr.Status.CascRefusal = refusal
	name := cascConfigMapName(controllerPrefix(cr))
	existing, err := r.client.GetConfigMap(ctx, name, cr.Namespace)
	if err != nil && refusal != nil {
		logger.Warn("read CASC seed failed; the seed keeps its content", "error", err)
		return
	}
	seed = cascSeedWithoutRefused(seed, existing, refusal)
	for key, pushedKey := range cascPushedDocs {
		if doc, ok := existing[pushedKey]; ok && doc != seed[key] {
			seed[pushedKey] = doc
		}
	}
	if err := r.client.CreateOrUpdateConfigMap(ctx, name, cr.Namespace, seed); err != nil {
		logger.Warn("failed to update CASC ConfigMap", "error", err)
	}
}
