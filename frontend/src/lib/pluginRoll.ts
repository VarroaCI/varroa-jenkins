/** removesPlugin reports whether a plugin leaves the list. A version change has a "+" and a "-" line. */
export function removesPlugin(changes: string[]): boolean {
  const id = (line: string) => line.slice(1).split(":")[0];
  const added = new Set(changes.filter((c) => c.startsWith("+")).map(id));
  return changes.some((c) => c.startsWith("-") && !added.has(id(c)));
}
