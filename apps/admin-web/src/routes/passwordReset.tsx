import { createRoute, Link, useSearch } from "@tanstack/react-router";
import { useState, type CSSProperties, type FormEvent } from "react";
import { z } from "zod";
import { clientChannelHeaders } from "@/lib/api/channel";
import { config } from "@/lib/config";
import { Route as RootRoute } from "./__root";
import { mobileFormStyles } from "./login";

/**
 * Password-reset route (Wave M-3, feature #296).
 *
 * Two phases on a single page:
 *   1. ?token absent  -> "Request reset" form posts to
 *      POST /v1/auth/password-reset/request and shows a 202 confirmation
 *      regardless of whether the email is known (anti-enumeration).
 *   2. ?token=<hex>   -> "Set new password" form posts to
 *      POST /v1/auth/password-reset/confirm with the token + new password.
 *      The same form (SetPasswordForm) serves /verify-email.
 *
 * Mobile fitness (M-3):
 *   - Reuses the same minHeight 44 inputs / submit + 360 px-safe layout
 *     from /login (see mobileFormStyles).
 *   - inputMode="email" on the request form; type="password" with
 *     autoComplete="new-password" on the confirm form so password
 *     managers can suggest a strong password.
 *   - The error alert is position: sticky top: 0 so the on-screen keyboard
 *     cannot hide it.
 */

const requestSchema = z.object({
  email: z.string().trim().toLowerCase().email({ message: "Type a correct e-mail address." }),
});

const confirmSchema = z.object({
  password: z
    .string()
    .min(8, { message: "The password must have 8 characters or more." })
    .max(72, { message: "The password must have 72 characters or less." }),
});

interface PasswordResetSearch {
  readonly token?: string;
}

export const Route = createRoute({
  getParentRoute: () => RootRoute,
  path: "/password-reset",
  component: PasswordResetRoute,
  validateSearch: (raw: Record<string, unknown>): PasswordResetSearch => {
    const t = raw.token;
    return { token: typeof t === "string" && t.length > 0 ? t : undefined };
  },
});

function PasswordResetRoute() {
  const search = useSearch({ from: Route.id }) as PasswordResetSearch;
  return search.token === undefined ? (
    <RequestForm />
  ) : (
    <ConfirmForm token={search.token} />
  );
}

function RequestForm() {
  const [email, setEmail] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  const onSubmit = async (ev: FormEvent<HTMLFormElement>) => {
    ev.preventDefault();
    setError(null);
    const parsed = requestSchema.safeParse({ email });
    if (!parsed.success) {
      setError(parsed.error.issues[0]?.message ?? "This e-mail address is not correct. Check it and try again.");
      return;
    }
    setSubmitting(true);
    try {
      const res = await fetch(`${config.apiBaseUrl}/v1/auth/password-reset/request`, {
        method: "POST",
        headers: { "Content-Type": "application/json", Accept: "application/json", ...clientChannelHeaders },
        body: JSON.stringify({ email: parsed.data.email }),
        credentials: "omit",
      });
      if (!res.ok && res.status !== 202) {
        setError(`reset.request_failed: HTTP ${res.status}`);
        return;
      }
      setDone(true);
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : "We could not reach the server. Please try again.");
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <section
      aria-labelledby="reset-request-heading"
      style={mobileFormStyles.pageStyle}
      data-testid="password-reset-request"
    >
      <h1 id="reset-request-heading" style={headingStyle}>
        Set a new password
      </h1>
      <p style={subStyle}>
        Type the e-mail address of your operator account. If we find it,
        we will send a link that works one time.
      </p>
      {error !== null ? (
        <div role="alert" aria-live="assertive" style={mobileFormStyles.alertStyle} data-testid="reset-error">
          {error}
        </div>
      ) : null}
      {done ? (
        <div
          role="status"
          aria-live="polite"
          style={successStyle}
          data-testid="reset-request-done"
        >
          If we have this e-mail address, we send a link to it. Examine your
          inbox (and your server log in development).
        </div>
      ) : (
        <form onSubmit={onSubmit} style={formStyle} noValidate>
          <label style={labelStyle}>
            <span>E-mail</span>
            <input
              type="email"
              inputMode="email"
              autoComplete="username"
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              style={mobileFormStyles.inputStyle}
              data-testid="reset-email"
            />
          </label>
          <button
            type="submit"
            disabled={submitting}
            style={mobileFormStyles.submitStyle}
            data-testid="reset-submit"
          >
            {submitting ? "Sending…" : "Send the link"}
          </button>
        </form>
      )}
      <p style={hintStyle}>
        <Link to="/login" style={mobileFormStyles.linkStyle}>
          Back to sign in
        </Link>
      </p>
    </section>
  );
}

function ConfirmForm(props: { readonly token: string }) {
  return <SetPasswordForm token={props.token} endpoint="/v1/auth/password-reset/confirm" copy={resetCopy} />;
}

/** What the "choose a password" form says and how its test ids start. */
export interface SetPasswordCopy {
  readonly testId: string;
  readonly heading: string;
  readonly intro: string;
  readonly submit: string;
  readonly submitting: string;
  readonly done: string;
  /** Text for an answer code the page explains itself; undefined keeps "code: message". */
  readonly describeError?: (code: string) => string | undefined;
}

const resetCopy: SetPasswordCopy = {
  testId: "password-reset-confirm",
  heading: "Select a new password",
  intro: "Select a strong password (8–72 characters). The link works one time.",
  submit: "Update password",
  submitting: "Updating…",
  done: "We saved your new password.",
};

/**
 * Sends the token of an e-mailed link with the chosen password. Returns null
 * when the password is saved, otherwise the text to show.
 */
export async function postNewPassword(
  endpoint: string,
  token: string,
  password: string,
  describeError?: SetPasswordCopy["describeError"],
): Promise<string | null> {
  const parsed = confirmSchema.safeParse({ password });
  if (!parsed.success) {
    return parsed.error.issues[0]?.message ?? "This password is not correct. Check it and try again.";
  }
  try {
    const res = await fetch(`${config.apiBaseUrl}${endpoint}`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Accept: "application/json", ...clientChannelHeaders },
      body: JSON.stringify({ token, new_password: parsed.data.password }),
      credentials: "omit",
    });
    if (res.ok) return null;
    const body = (await safeJson(res)) as { error?: { code?: string; message?: string } } | null;
    const code = body?.error?.code ?? `http.${res.status}`;
    const msg = body?.error?.message ?? `HTTP ${res.status}`;
    return describeError?.(code) ?? `${code}: ${msg}`;
  } catch (cause) {
    return cause instanceof Error ? cause.message : "We could not reach the server. Please try again.";
  }
}

/**
 * The "choose a password" form of an e-mailed one-time link. Used by the
 * password reset and by the e-mail confirmation (/verify-email).
 */
export function SetPasswordForm(props: {
  readonly token: string;
  readonly endpoint: string;
  readonly copy: SetPasswordCopy;
}) {
  const [password, setPassword] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState(false);
  const [submitting, setSubmitting] = useState(false);

  const onSubmit = async (ev: FormEvent<HTMLFormElement>) => {
    ev.preventDefault();
    setError(null);
    setSubmitting(true);
    const failure = await postNewPassword(props.endpoint, props.token, password, props.copy.describeError);
    setSubmitting(false);
    if (failure === null) setDone(true);
    else setError(failure);
  };

  return (
    <SetPasswordView
      copy={props.copy}
      password={password}
      error={error}
      done={done}
      submitting={submitting}
      onPassword={setPassword}
      onSubmit={onSubmit}
    />
  );
}

export function SetPasswordView(props: {
  readonly copy: SetPasswordCopy;
  readonly password: string;
  readonly error: string | null;
  readonly done: boolean;
  readonly submitting: boolean;
  readonly onPassword: (value: string) => void;
  readonly onSubmit: (ev: FormEvent<HTMLFormElement>) => void;
}) {
  const { copy, password, error, done, submitting } = props;
  return (
    <section
      aria-labelledby="reset-confirm-heading"
      style={mobileFormStyles.pageStyle}
      data-testid={copy.testId}
    >
      <h1 id="reset-confirm-heading" style={headingStyle}>
        {copy.heading}
      </h1>
      <p style={subStyle}>{copy.intro}</p>
      {error !== null ? (
        <div role="alert" aria-live="assertive" style={mobileFormStyles.alertStyle} data-testid="reset-error">
          {error}
        </div>
      ) : null}
      {done ? (
        <div role="status" aria-live="polite" style={successStyle} data-testid="reset-confirm-done">
          {copy.done} Now you can{" "}
          <Link to="/login" style={mobileFormStyles.linkStyle}>
            sign in
          </Link>
          .
        </div>
      ) : (
        <form onSubmit={props.onSubmit} style={formStyle} noValidate>
          <label style={labelStyle}>
            <span>New password</span>
            <input
              type="password"
              inputMode="text"
              autoComplete="new-password"
              value={password}
              onChange={(e) => props.onPassword(e.target.value)}
              style={mobileFormStyles.inputStyle}
              data-testid="reset-password"
              minLength={8}
              maxLength={72}
            />
          </label>
          <button
            type="submit"
            disabled={submitting}
            style={mobileFormStyles.submitStyle}
            data-testid="reset-submit"
          >
            {submitting ? copy.submitting : copy.submit}
          </button>
        </form>
      )}
    </section>
  );
}

async function safeJson(res: Response): Promise<unknown> {
  try {
    return await res.json();
  } catch {
    return null;
  }
}

const headingStyle: CSSProperties = { margin: 0, fontSize: 22, fontWeight: 600 };
const subStyle: CSSProperties = { margin: 0, fontSize: 14, color: "#475569" };
const formStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 12,
  width: "100%",
};
const labelStyle: CSSProperties = {
  display: "flex",
  flexDirection: "column",
  gap: 4,
  fontSize: 13,
  fontWeight: 500,
  color: "#0f172a",
  width: "100%",
};
const hintStyle: CSSProperties = {
  margin: 0,
  fontSize: 13,
  color: "#475569",
  textAlign: "center",
};
const successStyle: CSSProperties = {
  fontSize: 14,
  background: "#ecfdf5",
  border: "1px solid #bbf7d0",
  color: "#065f46",
  padding: "10px 12px",
  borderRadius: 6,
  width: "100%",
  boxSizing: "border-box",
};

// Exported pure helpers for unit tests (Wave M-3, feature #296).
export const __test = {
  requestSchema,
  confirmSchema,
};
