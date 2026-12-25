import { createRoute, Link, useSearch } from "@tanstack/react-router";
import { useEffect, useState, type CSSProperties } from "react";
import { clientChannelHeaders } from "@/lib/api/channel";
import { config } from "@/lib/config";
import { Route as RootRoute } from "./__root";
import { mobileFormStyles } from "./login";
import { SetPasswordForm, type SetPasswordCopy } from "./passwordReset";

/**
 * E-mail confirmation route: the link of the registration e-mail.
 *
 *   1. GET /v1/auth/verify?token= tells whether the link works. It changes
 *      nothing, so opening the page does not confirm the address.
 *   2. The person chooses a password; POST /v1/auth/verify confirms the
 *      address and saves the password together.
 */

interface VerifyEmailSearch {
  readonly token?: string;
}

export const Route = createRoute({
  getParentRoute: () => RootRoute,
  path: "/verify-email",
  component: VerifyEmailRoute,
  validateSearch: (raw: Record<string, unknown>): VerifyEmailSearch => {
    const token = raw.token;
    return { token: typeof token === "string" && token.length > 0 ? token : undefined };
  },
});

type Status = "missing" | "checking" | "ready" | "failed" | "unavailable";

const LINK_FAILED =
  "This link does not work. It is not correct, it expired, or you used it before. " +
  "To get a new link, use “Get a new link” below.";

const verifyCopy: SetPasswordCopy = {
  testId: "verify-email-password",
  heading: "Confirm your e-mail and choose a password",
  intro:
    "Choose a password for your account (8–72 characters). This confirms your e-mail address. " +
    "The new password replaces the one from the registration.",
  submit: "Confirm and save password",
  submitting: "Saving…",
  done: "We confirmed your e-mail address and saved your password.",
  describeError: (code) => {
    if (code === "auth.token_not_found" || code === "auth.token_already_used" || code === "auth.token_expired") {
      return "This link does not work any more. It expired, or you used it before.";
    }
    if (code === "auth.rate_limited") return "Too many tries. Wait 15 minutes and try again.";
    return undefined;
  },
};

/** Asks the server whether the token works. Rejects only when aborted. */
async function checkToken(token: string, signal?: AbortSignal): Promise<Status> {
  try {
    const res = await fetch(`${config.apiBaseUrl}/v1/auth/verify?token=${encodeURIComponent(token)}`, {
      method: "GET",
      headers: { Accept: "application/json", ...clientChannelHeaders },
      credentials: "omit",
      signal,
    });
    if (res.ok) return "ready";
    return res.status === 400 || res.status === 404 || res.status === 410 ? "failed" : "unavailable";
  } catch (error: unknown) {
    if (signal?.aborted === true) throw error;
    return "unavailable";
  }
}

function VerifyEmailRoute() {
  const search = useSearch({ from: Route.id }) as VerifyEmailSearch;
  const [status, setStatus] = useState<Status>(search.token === undefined ? "missing" : "checking");

  useEffect(() => {
    if (search.token === undefined) {
      setStatus("missing");
      return;
    }
    const controller = new AbortController();
    setStatus("checking");
    checkToken(search.token, controller.signal).then(
      (next) => {
        if (!controller.signal.aborted) setStatus(next);
      },
      () => undefined,
    );
    return () => controller.abort();
  }, [search.token]);

  return <VerifyEmailView status={status} token={search.token} />;
}

function VerifyEmailView(props: { readonly status: Status; readonly token: string | undefined }) {
  const { status, token } = props;
  if (status === "ready" && token !== undefined) {
    return <SetPasswordForm token={token} endpoint="/v1/auth/verify" copy={verifyCopy} />;
  }
  const message =
    status === "missing"
      ? "This link has no token. Please use the link from your e-mail without changes."
      : status === "failed"
        ? LINK_FAILED
        : status === "unavailable"
          ? "We could not check the link. Wait a minute and open the link again."
          : "Checking the link…";
  return (
    <section aria-labelledby="verify-email-heading" style={mobileFormStyles.pageStyle} data-testid="verify-email">
      <h1 id="verify-email-heading" style={headingStyle}>Confirm your e-mail</h1>
      <p role={status === "checking" ? "status" : "alert"} aria-live="polite" style={messageStyle}>
        {message}
      </p>
      {status === "failed" ? (
        <Link to="/password-reset" style={mobileFormStyles.linkStyle}>Get a new link</Link>
      ) : null}
      {status !== "checking" ? <Link to="/login" style={mobileFormStyles.linkStyle}>Go to sign in</Link> : null}
    </section>
  );
}

const headingStyle: CSSProperties = { margin: 0, fontSize: 22, fontWeight: 600 };
const messageStyle: CSSProperties = { margin: 0, fontSize: 14, color: "#475569" };

// Exported for unit tests.
export const __test = { VerifyEmailView, checkToken, verifyCopy };
