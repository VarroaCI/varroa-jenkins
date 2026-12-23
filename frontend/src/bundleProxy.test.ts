import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import { join } from "node:path";

// The proxy of the dashboard must pass the git bundle of an agent task run. The
// default body limit of nginx is 1 MiB, and a bundle can have 32 MiB.
const conf = readFileSync(join(import.meta.dirname, "..", "nginx.conf"), "utf8");

// block returns the text of one location.
function block(head: string): string {
  const start = conf.indexOf(head);
  expect(start, head).toBeGreaterThan(-1);
  return conf.slice(start, conf.indexOf("\n    }", start));
}

const lines = (text: string) => text.split("\n").slice(1).map((l) => l.trim()).filter(Boolean);

describe("nginx.conf", () => {
  const head = "location ~ ^/api/v1/task-runs/[^/]+/bundle$ {";

  it("passes a bundle of any size as a stream", () => {
    expect(lines(block(head))).toContain("client_max_body_size 0;");
    expect(lines(block(head))).toContain("proxy_request_buffering off;");
  });

  it("matches only the bundle route", () => {
    const pattern = new RegExp(head.slice("location ~ ".length, -" {".length));
    expect(pattern.test("/api/v1/task-runs/0193e7c4-5a10-7c3e-9b1f-4d2a6c8e0f17/bundle")).toBe(true);
    for (const path of ["/api/v1/task-runs/a/result", "/api/v1/task-runs/a/b/bundle", "/api/v1/bundles", "/api/v1/task-runs/a/bundle/x"]) {
      expect(pattern.test(path), path).toBe(false);
    }
  });

  it("keeps each proxy line of the API location", () => {
    const own = lines(block(head));
    for (const line of lines(block("location /api/ {"))) expect(own).toContain(line);
  });

  it("removes the body limit for no other location", () => {
    expect(conf.split("client_max_body_size").length).toBe(2);
  });
});
