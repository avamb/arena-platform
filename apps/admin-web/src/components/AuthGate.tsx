/**
 * <AuthGate /> blocks the admin shell from rendering authenticated
 * surfaces until /v1/me has either succeeded or definitively failed.
 *
 * Behaviour matrix (SAUI-02 steps 4, 8):
 *   - initializing      -> <LoadingScreen />
 *   - unauthenticated   -> redirect to /login (also: if currently on
 *                          /login, just render children so the form is
 *                          reachable).
 *   - authenticating    -> outside /login show LoadingScreen; on /login keep
 *                          the form mounted so submit state/errors survive.
 *   - authenticated     -> render children
 *   - me_failed         -> render a hard error recovery screen ("clear
 *                          recovery") with Retry + Sign out actions.
 *                          Admin content is NOT rendered behind this
 *                          screen — the operator must explicitly retry
 *                          or sign out so a malformed /v1/me cannot
 *                          silently strip permissions.
 *   - authenticated but /v1/me says platform_staff === false
 *                       -> <StaffOnlyScreen />: the console is for Arena
 *                          staff only, organizers work in the event center.
 *                          Nothing of the console renders behind it.
 */
import { useEffect, type ReactNode, type CSSProperties } from "react";
import { useNavigate, useRouterState } from "@tanstack/react-router";
import { LoadingScreen } from "@/components/LoadingScreen";
import { StaffOnlyScreen } from "@/components/StaffOnlyScreen";
import { useAuth } from "@/lib/auth/useAuth";

interface AuthGateProps {
  readonly children: ReactNode;
}

// Routes an anonymous visitor may open directly. /password-reset and its
// email-link alias /reset-password MUST be reachable without a session —
// the reset email lands in a browser that has never signed in (AB-23/#409:
// gating them on /login stranded the operator on an eternal
// "Redirecting to sign-in" spinner). The same holds for every other page a
// letter links to: /verify-email and /accept-invite.
const PUBLIC_PATHS: ReadonlySet<string> = new Set([
  "/accept-invite",
  "/verify-email",
  "/login",
  "/password-reset",
  "/reset-password",
]);

export function AuthGate({ children }: AuthGateProps) {
  const auth = useAuth();
  const navigate = useNavigate();
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const onLogin = pathname === "/login";
  const onPublic = PUBLIC_PATHS.has(pathname);
  // An older API does not send the field: only an explicit false blocks.
  const notStaff = auth.status === "authenticated" && auth.me?.platform_staff === false;

  useEffect(() => {
    if (auth.status === "unauthenticated" && !onPublic) {
      void navigate({ to: "/login", replace: true });
    }
  }, [auth.status, onPublic, navigate]);

  // Already authenticated and the operator landed on /login -> push them
  // to the workspace.
  useEffect(() => {
    if (auth.status === "authenticated" && onLogin && !notStaff) {
      void navigate({ to: "/", replace: true });
    }
  }, [auth.status, onLogin, notStaff, navigate]);

  if (auth.status === "initializing") {
    return <LoadingScreen label="Restoring session…" />;
  }

  if (notStaff) {
    return <StaffOnlyScreen />;
  }

  if (auth.status === "authenticating" && !onPublic) {
    return <LoadingScreen label="Signing in…" />;
  }

  if (auth.status === "me_failed") {
    return (
      <div role="alert" style={recoveryStyle}>
        <h1 style={{ margin: 0, fontSize: 20 }}>We did not load your profile</h1>
        <p style={{ margin: "8px 0", fontSize: 13 }}>
          The admin console did not load <code>/v1/me</code>. The admin
          pages stay closed until your profile loads. Press Retry. If the
          problem stays, sign out and sign in again.
        </p>
        {auth.meError ? (
          <pre style={errorBoxStyle}>
            {auth.meError.code}: {auth.meError.message}
          </pre>
        ) : null}
        <div style={{ display: "flex", gap: 8 }}>
          <button type="button" onClick={() => void auth.refreshMe()} style={primaryBtn}>
            Retry
          </button>
          <button type="button" onClick={() => void auth.logout()} style={secondaryBtn}>
            Sign out
          </button>
        </div>
      </div>
    );
  }

  if (auth.status === "unauthenticated" && !onPublic) {
    // Effect above will navigate momentarily; show a loader instead of
    // flashing protected content.
    return <LoadingScreen label="Redirecting to sign-in…" />;
  }

  return <>{children}</>;
}

const recoveryStyle: CSSProperties = {
  fontFamily: "system-ui, -apple-system, Segoe UI, sans-serif",
  padding: 24,
  maxWidth: 640,
  margin: "10vh auto",
  border: "1px solid #b91c1c",
  borderRadius: 6,
  background: "#fff1f2",
  color: "#7f1d1d",
};

const errorBoxStyle: CSSProperties = {
  whiteSpace: "pre-wrap",
  background: "#fee2e2",
  padding: 12,
  borderRadius: 4,
  fontSize: 12,
  margin: "12px 0",
};

const primaryBtn: CSSProperties = {
  padding: "6px 14px",
  border: "1px solid #7f1d1d",
  background: "#7f1d1d",
  color: "#fff",
  borderRadius: 4,
  cursor: "pointer",
  fontSize: 13,
};

const secondaryBtn: CSSProperties = {
  padding: "6px 14px",
  border: "1px solid #7f1d1d",
  background: "#fff",
  color: "#7f1d1d",
  borderRadius: 4,
  cursor: "pointer",
  fontSize: 13,
};
