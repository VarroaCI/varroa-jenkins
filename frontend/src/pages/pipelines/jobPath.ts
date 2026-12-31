/**
 * stripTenantFolder returns the folder-relative remainder of jobPath. It
 * mirrors the server's stripFolder (internal/api/authorizer_tenant.go): an
 * empty tenantFolder leaves jobPath unchanged, jobPath equal to tenantFolder
 * strips to the empty string, and jobPath under "<tenantFolder>/" strips
 * that prefix. jobPath is returned unchanged when it does not carry the
 * tenantFolder prefix at all.
 */
export function stripTenantFolder(tenantFolder: string, jobPath: string): string {
  if (tenantFolder === "") return jobPath;
  if (jobPath === tenantFolder) return "";
  const prefix = `${tenantFolder}/`;
  return jobPath.startsWith(prefix) ? jobPath.slice(prefix.length) : jobPath;
}

/**
 * testCaseHref returns the history page path of one test case. The job path
 * and the case key each take one path segment. The case key is opaque and
 * can hold a "/", so it is encoded as one segment and never parsed.
 */
export function testCaseHref(tenant: string, jobPath: string, caseKey: string): string {
  return `/pipelines/${encodeURIComponent(tenant)}/${encodeURIComponent(jobPath)}/tests/${encodeURIComponent(caseKey)}`;
}

/** JOB_SEGMENT is the position of the job in /pipelines/{tenant}/{job}/... */
export const JOB_SEGMENT = 2;

/**
 * pathSegment reads one segment of the raw URL path, decoded once. A negative
 * index counts from the end. The param of the router is not safe for a job path
 * or a case key: it turns every "%2F" of a segment into "/", and a name can hold
 * the text "%2F".
 */
export function pathSegment(pathname: string, index: number): string | undefined {
  const segment = pathname.split("/").filter((s) => s !== "").slice(index)[0];
  if (!segment) return undefined;
  try {
    return decodeURIComponent(segment);
  } catch {
    return undefined;
  }
}

/** lastPathSegment reads the last segment of the raw URL path, decoded once. */
export function lastPathSegment(pathname: string): string | undefined {
  return pathSegment(pathname, -1);
}

/** The route state a case link passes. The history page names the class
 * and the test from this state, and never parses the case key. */
export interface TestCaseLinkState {
  className: string;
  name: string;
}
