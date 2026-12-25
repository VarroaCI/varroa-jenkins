package bundle

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/varroaci/varroa-jenkins/internal/bundle/pipelinetemplate"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items"
	"github.com/varroaci/varroa-jenkins/internal/jenkins/items/lint"
)

// lineBreaks holds each character that ends a line in the content key or in a
// YAML document that takes the value.
const lineBreaks = "\n\r\u0085\u2028\u2029"

// CheckVariables returns one error for each fault of a variable. The first
// kind is a variable that FormatVariables cannot hold: ParseVariables would
// lose text or change another variable. The second kind is a value that names a
// variable of the bundle or of InjectedVariableNames. VarsReplacer makes one
// pass, so such a value never resolves. The escaped form ^${name} is literal
// text for Jenkins, and it is no fault.
//
// An error never quotes a value, which can be a secret by mistake. A name with
// a colon or a line break can hold a part of a value, so no error quotes it.
// The space at the start and the end of a value is not content.
func CheckVariables(vars Variables) []string {
	known := make(map[string]bool, len(vars)+len(InjectedVariableNames))
	for _, name := range InjectedVariableNames {
		known[name] = true
	}
	for name := range vars {
		if !strings.ContainsAny(name, ":"+lineBreaks) {
			known[name] = true
		}
	}
	knownNames := slices.Sorted(maps.Keys(known))

	var errs []string
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		if strings.ContainsAny(name, ":"+lineBreaks) {
			errs = append(errs, "a variable name of the bundle or of a catalog item has a colon or a line break")
			continue
		}
		if name != strings.TrimSpace(name) || strings.HasPrefix(name, "#") {
			errs = append(errs, fmt.Sprintf("variable %q: the name cannot have a space at its start or end, or a \"#\" at its start", name))
		}
		if strings.ContainsAny(strings.TrimSpace(vars[name]), lineBreaks) {
			errs = append(errs, fmt.Sprintf("variable %q: the value has a line break; a variable value is one line", name))
		}
		value := strings.ReplaceAll(vars[name], "^${", " ")
		if !strings.Contains(value, "${") {
			continue
		}
		for _, other := range knownNames {
			if strings.Contains(value, "${"+other+"}") {
				errs = append(errs, fmt.Sprintf("variable %q: the value names the variable %q; a value cannot name a variable", name, other))
			}
		}
	}
	return errs
}

// FormatVariables writes the variables.yaml of a content ConfigMap, sorted by
// name. ParseVariables reads it back. The caller refuses each variable that
// CheckVariables reports.
func FormatVariables(vars Variables) string {
	lines := make([]string, 0, len(vars))
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		lines = append(lines, name+": "+strings.TrimSpace(vars[name]))
	}
	return strings.Join(lines, "\n")
}

// parseVariablesFile reads a variable file of a bundle source. The format is
// that of ParseVariables, but a line that is no variable is an error, because
// a YAML block or a folded value would lose it. The error names the line and
// never quotes it.
func parseVariablesFile(text string) (Variables, error) {
	indent, hasValue := 0, false
	for i, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		broken := strings.ContainsAny(trimmed, lineBreaks)
		if !broken && (trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" || trimmed == "...") {
			continue
		}
		lineIndent := len(line) - len(strings.TrimLeft(line, " \t"))
		_, value, ok := strings.Cut(trimmed, ":")
		if broken || !ok || (hasValue && lineIndent > indent) {
			return nil, fmt.Errorf("line %d is not a variable; write each variable as one \"name: value\" line", i+1)
		}
		value = strings.TrimSpace(value)
		indent, hasValue = lineIndent, value != "" && !strings.HasPrefix(value, "#")
	}
	return ParseVariables(text), nil
}

// ParseVariables reads the "name: value" lines of a content ConfigMap's
// variables.yaml. It skips blank lines and "#" comments. Each reader of the
// key uses it, so all read one format the same way.
func ParseVariables(varYAML string) Variables {
	vars := make(Variables)
	for _, line := range strings.Split(varYAML, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) == 2 {
			vars[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}
	return vars
}

// VarsReplacer builds one replacer that swaps each "${name}" of vars
// for its value. A strings.Replacer makes one pass and never scans a
// replacement again, so the order of the map never changes the result. A
// value that names another variable always keeps its "${". CheckVariables
// refuses such a value at the compose.
func VarsReplacer(vars Variables) *strings.Replacer {
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)
	pairs := make([]string, 0, 2*len(names))
	for _, name := range names {
		pairs = append(pairs, "${"+name+"}", vars[name])
	}
	return strings.NewReplacer(pairs...)
}

// RemainingVarRefs scans content for remaining ${var} placeholders.
// JCasC literal escapes (^${var}) are skipped: Jenkins strips the caret and
// the value is not Varroa's to resolve. JCasC secret-source references
// (${readFile:...}, ${base64:...}) are also skipped: they must reach Jenkins
// byte-for-byte so configuration-as-code's own SecretSourceResolver can
// resolve them at Jenkins startup.
func RemainingVarRefs(allowJcascSecretSources bool, contents ...string) []string {
	var found []string
	seen := make(map[string]bool)
	for _, c := range contents {
		for {
			start := strings.Index(c, "${")
			if start < 0 {
				break
			}
			rel := strings.Index(c[start:], "}")
			if rel < 0 {
				break
			}
			end := start + rel
			escaped := start > 0 && c[start-1] == '^'
			varName := c[start+2 : end]
			if !escaped && (!allowJcascSecretSources || !IsJCascSecretSourceRef(varName)) && !seen[varName] {
				found = append(found, varName)
				seen[varName] = true
			}
			c = c[end+1:]
		}
	}
	return found
}

// ParseTenantItems returns the items.yaml of a tenant bundle as the cell
// reads it. It resolves the tenant's own variables.yaml in one pass, then
// fails on any "${" reference left over, then parses with no unknown key.
// data is the content ConfigMap; a nil or empty items.yaml gives an empty
// manifest.
func ParseTenantItems(data map[string]string) (*items.Manifest, error) {
	resolved := VarsReplacer(ParseVariables(data["variables.yaml"])).Replace(data["items.yaml"])
	if unresolved := RemainingVarRefs(false, resolved); len(unresolved) > 0 {
		return nil, fmt.Errorf("items.yaml holds unresolved variables: %s", strings.Join(unresolved, ", "))
	}
	manifest, err := items.ParseStrict(resolved)
	if err != nil {
		return nil, fmt.Errorf("parse tenant items.yaml: %w", err)
	}
	return manifest, nil
}

// SplitDroppedItemKeys splits the top-level item keys that the composer
// dropped for a tenant. unknown names keys that no manifest field
// declares. declared names keys that Manifest declares, which a cell
// refuses or ignores.
func SplitDroppedItemKeys(data map[string]string) (unknown, declared []DroppedItemKey, err error) {
	keys, err := ParseDroppedItemKeys(data[DroppedItemKeysConfigMapKey])
	if err != nil {
		return nil, nil, err
	}
	for _, k := range keys {
		if items.IsManifestKey(k.Key) {
			declared = append(declared, k)
		} else {
			unknown = append(unknown, k)
		}
	}
	return unknown, declared, nil
}

// TenantItemsManifest returns a tenant's items.yaml re-rooted under
// folder, or the first item check it fails. It checks the dropped item
// keys, then parses with ParseTenantItems, then re-roots, then runs
// lint.CellRules. It runs no plugin-set check; that check needs the
// cell's resolved plugin set.
func TenantItemsManifest(folder string, data map[string]string) (*items.Manifest, error) {
	unknown, declared, err := SplitDroppedItemKeys(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", DroppedItemKeysConfigMapKey, err)
	}
	if len(unknown) > 0 {
		named := make([]string, 0, len(unknown))
		for _, k := range unknown {
			named = append(named, fmt.Sprintf("%q (from %s)", k.Key, k.Source))
		}
		return nil, fmt.Errorf("item manifest drops unknown top-level keys: %s", strings.Join(named, ", "))
	}
	for _, d := range declared {
		if d.Key == "root" {
			return nil, fmt.Errorf("item manifest sets top-level key \"root\" (from %s); a tenant may not set root", d.Source)
		}
	}
	manifest, err := ParseTenantItems(data)
	if err != nil {
		return nil, err
	}
	rerooted, err := items.ReRoot(manifest, folder)
	if err != nil {
		return nil, err
	}
	if findings := lint.Run(rerooted, lint.CellRules()); len(findings) > 0 {
		return nil, fmt.Errorf("items lint failed: %s", lint.Summary(findings))
	}
	return rerooted, nil
}

// LintTenantTemplates runs the cell rule set over the inline jenkinsfile
// of each template in fragment. It returns fragment without the failing
// templates, and the findings. A template with an scmDefinition has no
// body here and passes. A fragment that does not parse returns
// unchanged with no finding; InjectPipelineTemplates reports that fault.
func LintTenantTemplates(fragment string) (string, []lint.Finding) {
	docs, err := ParsePipelineTemplates(fragment)
	if err != nil {
		return fragment, nil
	}
	var findings []lint.Finding
	kept := make([]pipelinetemplate.Document, 0, len(docs))
	for _, doc := range docs {
		if doc.Spec.Jenkinsfile == "" {
			kept = append(kept, doc)
			continue
		}
		label := "pipeline template " + doc.Metadata.Name + "@" + doc.Spec.Version
		docFindings := lint.RunScript(doc.Spec.Jenkinsfile, label, lint.CellRules())
		if len(docFindings) == 0 {
			kept = append(kept, doc)
			continue
		}
		findings = append(findings, docFindings...)
	}
	if len(findings) == 0 {
		return fragment, nil
	}
	rendered, err := RenderPipelineTemplates(kept)
	if err != nil {
		return "", findings
	}
	return rendered, findings
}
