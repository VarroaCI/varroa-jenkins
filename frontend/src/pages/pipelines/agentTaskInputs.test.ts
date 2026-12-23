import { describe, expect, it } from "vitest";
import { MAX_INPUT_BYTES, MAX_INPUTS, runInputs, type InputRow } from "./agentTaskInputs";

const row = (key: string, value: string, id = 0): InputRow => ({ id, key, value });

describe("runInputs", () => {
  it("makes no inputs from a blank request and empty rows", () => {
    expect(runInputs("", [])).toEqual({});
    expect(runInputs(" \n", [row(" ", "")])).toEqual({});
  });

  it("sends the request as prompt with its lines, and each row with a trimmed key", () => {
    expect(runInputs("Fix it.\n\n- one\n", [row(" path ", " docs "), row("empty", "")])).toEqual({
      inputs: { prompt: "Fix it.\n\n- one\n", path: " docs ", empty: "" },
    });
  });

  it("takes prompt from a row when the request is blank", () => {
    expect(runInputs("", [row("prompt", "a")])).toEqual({ inputs: { prompt: "a" } });
  });

  it("keeps a key that an object prototype holds", () => {
    expect(JSON.stringify(runInputs("", [row("__proto__", "a")]).inputs)).toBe('{"__proto__":"a"}');
  });

  it("refuses a value with no key, a repeated key, and a second prompt", () => {
    expect(runInputs("", [row("", "a")]).problem).toBe("An input has a value and no key.");
    expect(runInputs("", [row("a", "1"), row("a ", "2")]).problem).toBe("Two inputs have the key a. Use another key.");
    expect(runInputs("", [row("prompt", ""), row("prompt", "")]).problem).toBe("Two inputs have the key prompt. Use another key.");
    expect(runInputs("x", [row("prompt", "y")]).problem).toBe("The request uses the key prompt. Use another key.");
  });

  it("counts the request as one of the inputs", () => {
    const rows = Array.from({ length: MAX_INPUTS }, (_, i) => row(`k${i}`, "v", i));
    expect(runInputs("", rows).problem).toBeUndefined();
    expect(runInputs("x", rows).problem).toBe("A run takes at most 16 inputs, and the request is one of them.");
  });

  it("counts the bytes of the JSON, not the characters", () => {
    // {"prompt":""} holds 13 bytes.
    const room = MAX_INPUT_BYTES - 13;
    expect(runInputs("a".repeat(room), []).problem).toBeUndefined();
    expect(runInputs("a".repeat(room + 1), []).problem).toBe("The inputs are 4097 bytes as JSON. The limit is 4096 bytes.");
    // A line break is two bytes in JSON, and é is two bytes in UTF-8.
    for (const pair of ["\n", "é"]) {
      const full = "x" + pair.repeat((room - 1) / 2);
      expect(runInputs(full, []).problem).toBeUndefined();
      expect(runInputs(`x${full}`, []).problem).toContain("4097 bytes");
    }
  });
});
