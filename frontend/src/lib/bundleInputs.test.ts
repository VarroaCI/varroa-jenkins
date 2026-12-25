import { describe, expect, it } from "vitest";
import type { ComposedInput } from "../types";
import { mergeBundleInputs, preservedInputs } from "./bundleInputs";

const inputOf = (name: string): ComposedInput => {
  if (name.startsWith("git")) return { gitSource: { repoURL: `https://example.com/${name}`, path: "." } };
  if (name.startsWith("oci")) return { ociSource: { ref: name } };
  return { itemRef: { name } };
};
const inputs = (names: string) => names.split(" ").filter(Boolean).map(inputOf);
const itemRefs = (names: string) => inputs(names).map((i) => i.itemRef!);

describe("mergeBundleInputs", () => {
  it.each([
    ["no edit", "git1 a oci1 b git2", "a b", "git1 a oci1 b git2"],
    ["an added item, inputs last", "a git1 oci1", "a new", "a new git1 oci1"],
    ["an added item, an item last", "a git1 b", "a b new", "a git1 b new"],
    ["an added item, no item before", "git1 oci1", "new", "new git1 oci1"],
    ["a removed item before the input", "a git1 b", "b", "git1 b"],
    ["a removed item after the input", "a git1 b", "a", "a git1"],
    ["all items replaced", "a git1 b oci1", "new", "git1 new oci1"],
    ["all items removed", "a git1 b oci1", "", "git1 oci1"],
    ["two items that change places", "a git1 b", "b a", "b git1 a"],
    ["a repeated item", "a a git1 b", "a b", "a git1 b"],
    ["no preserved input", "a b", "b new", "b new"],
  ])("%s", (_name, original, edited, want) => {
    expect(mergeBundleInputs(inputs(original), itemRefs(edited))).toEqual(inputs(want));
  });

  it("reads a missing list as empty", () => {
    expect(mergeBundleInputs(undefined, itemRefs("a"))).toEqual(inputs("a"));
  });
});

describe("preservedInputs", () => {
  it("answers each input that is not an item", () => {
    expect(preservedInputs(inputs("a git1 b oci1"))).toEqual(inputs("git1 oci1"));
    expect(preservedInputs(undefined)).toEqual([]);
  });
});
