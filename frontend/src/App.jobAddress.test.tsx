// The job of a build address and of a test case address, through the real route
// table. A Jenkins branch job can hold the text "%2F" in its name. The router
// param turns that text into "/", which names a job that does not exist.
import { afterAll, afterEach, beforeAll, beforeEach, expect, it } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { setupServer } from "msw/node";
import App, { queryClient } from "./App";
import { createHandlers } from "./test/handlers";
import { installMockEventSource } from "./test/mockEventSource";

const server = setupServer();
installMockEventSource();

const JOB = "acme/web/fix%2Fcache";
/** SEGMENT is the job path as one encoded segment. */
const SEGMENT = "acme%2Fweb%2Ffix%252Fcache";

let calls: string[] = [];
beforeAll(() => {
  server.listen({ onUnhandledRequest: () => {} });
  server.events.on("request:start", ({ request }) => { calls.push(new URL(request.url).pathname); });
});
beforeEach(() => {
  calls = [];
  queryClient.clear();
  localStorage.setItem("varroa_id_token", "test-token");
  server.use(
    http.get("/api/v1/runs/run-1", () => HttpResponse.json({
      runId: "run-1",
      jobPath: JOB,
      tenantFolder: "acme",
      tenant: "acme",
      status: "COMPLETED",
      result: "INTERRUPTED",
      buildNumber: 7,
      startedAt: "2026-01-01T00:00:00Z",
      endedAt: "2026-01-01T00:01:00Z",
      retryRunId: "run-2",
      stages: [],
      digest: {},
    })),
    http.get("/api/v1/pipelines/acme/jobs/:job/runs", () => HttpResponse.json({ items: [] })),
    http.get("/api/v1/pipelines/acme/jobs/:job", () => HttpResponse.json({ error: "not found" }, { status: 404 })),
    http.get("/api/v1/pipelines/acme/jobs/:job/tests/:case", () => HttpResponse.json({ items: [] })),
    ...createHandlers(),
  );
});
afterEach(() => {
  cleanup();
  server.resetHandlers();
  localStorage.clear();
});
afterAll(() => server.close());

/** jobCalls answers the distinct job segments of the job routes that the page called. */
const jobCalls = () => [...new Set(calls.flatMap((path) => /^\/api\/v1\/pipelines\/acme\/jobs\/([^/]+)/.exec(path)?.[1] ?? []))];

function open(path: string) {
  window.history.pushState({}, "", path);
  render(<App />);
}

it("reads the job of a build address one time", async () => {
  open(`/pipelines/acme/${SEGMENT}/run-1`);
  expect(await screen.findByRole("link", { name: "View retry" })).toHaveAttribute("href", `/pipelines/acme/${SEGMENT}/run-2`);
  await waitFor(() => expect(calls).toContain(`/api/v1/pipelines/acme/jobs/${SEGMENT}/runs`));
  expect(jobCalls()).toEqual([SEGMENT]);
});

it("reads the job of a test case address one time", async () => {
  // The job read has no answer here, so the page builds the job link from the address.
  open(`/pipelines/acme/${SEGMENT}/tests/FooTest%2Fbar`);
  expect(await screen.findByRole("link", { name: JOB })).toHaveAttribute("href", `/pipelines/acme/${SEGMENT}`);
  await waitFor(() => {
    expect(calls).toContain(`/api/v1/pipelines/acme/jobs/${SEGMENT}/tests/FooTest%2Fbar`);
    expect(calls).toContain(`/api/v1/pipelines/acme/jobs/${SEGMENT}`);
  });
  expect(jobCalls()).toEqual([SEGMENT]);
});
