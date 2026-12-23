// NotesCard lists notes. In run mode it sits on a build page, offers the
// Explain action, and takes a note from a person who may write the build.
// A writer can hide a note for every reader, and a reader can show the hidden
// notes again. In job mode it sits on a job page, lists the newest ten
// undismissed notes, and takes no note. A note from an assistant session and
// a note a person wrote share one list.
import { useEffect, useRef, useState } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Sparkles } from "lucide-react";
import {
  createRunNote,
  dismissRunNote,
  listJobNotes,
  listRunNotes,
  restoreRunNote,
} from "../../api/client";
import { ApiError } from "../../hooks/useApi";
import { Button } from "../../components/Button";
import { Card } from "../../components/Card";
import { useToast } from "../../components/Toast";
import { useAssistant } from "../../components/assistant/AssistantProvider";
import { useFeatures } from "../../context/FeaturesContext";
import { routeContext } from "../../components/assistant/routeContext";
import { Markdown } from "../../components/assistant/Markdown";
import { PausedBanner } from "../../components/assistant/PausedBanner";
import type { RunNote, RunNoteList } from "../../types/assistant";
import styles from "./NotesCard.module.css";

/** NOTE_LIMIT is the longest note body the record store keeps, in bytes. */
export const NOTE_LIMIT = 16384;

/** NOTE_FOLD_CHARS is the length above which a note folds. */
export const NOTE_FOLD_CHARS = 600;

/** NOTE_FOLD_LINES is the line count above which a note folds. */
export const NOTE_FOLD_LINES = 8;

/** isLongNote reports whether a note body folds behind Show more. */
export function isLongNote(body: string): boolean {
  return body.length > NOTE_FOLD_CHARS || body.split("\n").length > NOTE_FOLD_LINES;
}

export type NotesCardProps =
  | { mode: "run"; runId: string; canWrite: boolean; hasDigest: boolean }
  | { mode: "job"; tenant: string; job: string };

export function NotesCard(props: NotesCardProps) {
  if (props.mode === "run") return <RunNotes {...props} />;
  return <JobNotes tenant={props.tenant} job={props.job} />;
}

/** noteWriter names the writer of a note: the readable author, else the principal. */
function noteWriter(n: RunNote): string {
  return n.author ?? n.principal;
}

/**
 * NoteBody shows a note's Markdown. A long note starts folded, and Show more
 * opens it. The fold state belongs to the body, so each note keeps its own.
 */
function NoteBody({ id, body }: { id: string; body: string }) {
  const [open, setOpen] = useState(false);
  const long = isLongNote(body);
  const folded = long && !open;
  return (
    <>
      <div id={`note-body-${id}`} className={folded ? styles.folded : undefined}>
        <Markdown text={body} />
      </div>
      {long && (
        <Button
          variant="ghost"
          size="sm"
          className={styles.foldToggle}
          aria-expanded={open}
          aria-controls={`note-body-${id}`}
          onClick={() => setOpen((o) => !o)}
        >
          {open ? "Show less" : "Show more"}
        </Button>
      )}
    </>
  );
}

function JobNotes({ tenant, job }: { tenant: string; job: string }) {
  const notes = useQuery({
    queryKey: ["job-notes", tenant, job],
    queryFn: () => listJobNotes(tenant, job),
    retry: false,
  });
  const items: RunNote[] = notes.data?.items ?? [];
  if (items.length === 0) return null;
  return (
    <Card title="Notes">
      {items.map((n) => (
        <article key={n.id} id={`note-${n.id}`} tabIndex={-1} className={styles.note}>
          <div className={styles.meta}>
            {n.runId ? (
              <Link to={`/pipelines/${encodeURIComponent(tenant)}/${encodeURIComponent(job)}/${n.runId}`}>
                Build #{n.buildNumber ?? "?"}
              </Link>
            ) : (
              <span>Job note</span>
            )}
            <span>{noteWriter(n)}</span>
            <time dateTime={n.createdAt}>{new Date(n.createdAt).toLocaleString()}</time>
          </div>
          <NoteBody id={n.id} body={n.body} />
        </article>
      ))}
    </Card>
  );
}

function RunNotes({ runId, canWrite, hasDigest }: { runId: string; canWrite: boolean; hasDigest: boolean }) {
  const assistant = useAssistant();
  const features = useFeatures();
  const navigate = useNavigate();
  const location = useLocation();
  const queryClient = useQueryClient();
  const { toast } = useToast();
  const [draft, setDraft] = useState("");
  const [error, setError] = useState("");
  const [askAgain, setAskAgain] = useState<string | null>(null);
  const [showDismissed, setShowDismissed] = useState(false);
  const [focusToggle, setFocusToggle] = useState(false);
  // Ask again unmounts after its click, so both buttons name Explain as the drawer opener.
  const explainRef = useRef<HTMLButtonElement | null>(null);
  const toggleRef = useRef<HTMLButtonElement | null>(null);

  const notes = useQuery({
    queryKey: ["run-notes", runId],
    queryFn: () => listRunNotes(runId),
    retry: false,
  });
  const all: RunNote[] = notes.data?.items ?? [];
  const live = all.filter((n) => !n.dismissal);
  const dismissedCount = all.length - live.length;
  const shown = showDismissed ? all : live;
  const newestAnswer = [...live].reverse().find((n) => n.sessionId);

  // After a dismiss hides the note, its article leaves the page. Focus moves to
  // the header toggle, which still exists.
  useEffect(() => {
    if (focusToggle) {
      toggleRef.current?.focus();
      setFocusToggle(false);
    }
  }, [focusToggle]);

  const post = useMutation({
    mutationFn: (body: string) => createRunNote(runId, { body }),
    onSuccess: () => {
      setDraft("");
      setError("");
      void queryClient.invalidateQueries({ queryKey: ["run-notes", runId] });
    },
    onError: (err) => {
      if (err instanceof ApiError && err.code === "note_too_long") {
        setError("The note is longer than 16384 bytes. Shorten it.");
      } else {
        setError("The note was not saved.");
      }
    },
  });

  const dismiss = useMutation({
    mutationFn: ({ id, restore }: { id: string; restore: boolean }) =>
      restore ? restoreRunNote(runId, id) : dismissRunNote(runId, id),
    onSuccess: (note, vars) => {
      queryClient.setQueryData<RunNoteList>(["run-notes", runId], (old) =>
        old ? { ...old, items: old.items.map((n) => (n.id === note.id ? note : n)) } : old,
      );
      void queryClient.invalidateQueries({ queryKey: ["run-notes", runId] });
      void queryClient.invalidateQueries({ queryKey: ["job-notes"] });
      toast(vars.restore ? "Note restored" : "Note dismissed");
      if (!vars.restore && !showDismissed) setFocusToggle(true);
    },
    onError: (_err, vars) => {
      toast(vars.restore ? "The note was not restored." : "The note was not dismissed.");
    },
  });

  const explain = () => {
    if (!assistant.switchOn) {
      navigate("/profile?tab=assistant", { state: { from: "explain" } });
      return;
    }
    if (newestAnswer) {
      const el = document.getElementById(`note-${newestAnswer.id}`);
      el?.scrollIntoView?.();
      el?.focus();
      setAskAgain(newestAnswer.id);
      return;
    }
    assistant.explainRun(runId, routeContext(location.pathname, features, assistant.hint), explainRef.current ?? undefined);
  };

  const askAgainNow = () => {
    assistant.explainRun(runId, routeContext(location.pathname, features, assistant.hint), explainRef.current ?? undefined);
    setAskAgain(null);
  };

  const bytes = new TextEncoder().encode(draft).length;

  const headerRight =
    dismissedCount > 0 ? (
      <Button ref={toggleRef} variant="ghost" size="sm" onClick={() => setShowDismissed((s) => !s)}>
        {showDismissed ? `Hide dismissed (${dismissedCount})` : `Show dismissed (${dismissedCount})`}
      </Button>
    ) : undefined;

  return (
    <Card title="Notes" headerRight={headerRight}>
      {assistant.paused && <PausedBanner />}
      {hasDigest && assistant.canUse && (
        <div className={styles.explainRow}>
          <Button ref={explainRef} variant="ghost" size="sm" disabled={assistant.paused} onClick={explain}>
            <Sparkles size={14} aria-hidden /> Explain this failure
          </Button>
          {askAgain && (
            <Button variant="ghost" size="sm" onClick={askAgainNow}>Ask again</Button>
          )}
        </div>
      )}
      {all.length === 0 && <p className={styles.empty}>No notes on this build.</p>}
      {all.length > 0 && shown.length === 0 && (
        <p className={styles.empty}>Every note on this build is dismissed.</p>
      )}
      {shown.map((n) => {
        const pending = dismiss.isPending && dismiss.variables?.id === n.id;
        return (
          <article
            key={n.id}
            id={`note-${n.id}`}
            tabIndex={-1}
            className={n.dismissal ? `${styles.note} ${styles.dismissed}` : styles.note}
          >
            <div className={styles.meta}>
              {n.sessionId && <Sparkles size={12} aria-label="Assistant answer" />}
              <span>{n.sessionId ? `Assistant answer for ${noteWriter(n)}` : noteWriter(n)}</span>
              <time dateTime={n.createdAt} title={new Date(n.createdAt).toLocaleString()}>
                {new Date(n.createdAt).toLocaleString()}
              </time>
              {canWrite && (
                <Button
                  variant="ghost"
                  size="sm"
                  className={styles.noteAction}
                  disabled={pending}
                  onClick={() => dismiss.mutate({ id: n.id, restore: !!n.dismissal })}
                >
                  {n.dismissal ? "Restore" : "Dismiss"}
                </Button>
              )}
            </div>
            {n.dismissal && (
              <p className={styles.dismissedLine}>
                Dismissed by {n.dismissal.actor} on {new Date(n.dismissal.at).toLocaleString()}
              </p>
            )}
            <NoteBody id={n.id} body={n.body} />
          </article>
        );
      })}
      {canWrite && (
        <form
          className={styles.compose}
          onSubmit={(e) => {
            e.preventDefault();
            if (draft.trim()) post.mutate(draft.trim());
          }}
        >
          <textarea
            aria-label="Write a note"
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
          />
          <span className={styles.count}>{bytes} / {NOTE_LIMIT}</span>
          {error && <p role="alert" className={styles.error}>{error}</p>}
          <Button type="submit" size="sm" disabled={!draft.trim() || bytes > NOTE_LIMIT}>Post</Button>
        </form>
      )}
    </Card>
  );
}
