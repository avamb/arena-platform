import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, describe, expect, it, vi } from "vitest";

vi.mock("@tanstack/react-router", () => ({
  createRoute: () => ({}),
  Link: ({ children, to }: { children: unknown; to: string }) => <a href={to}>{children as string}</a>,
  useNavigate: () => vi.fn(),
  useSearch: () => ({ token: "tok" }),
}));
vi.mock("./__root", () => ({ Route: {} }));

const { __test } = await import("./verifyEmail");
const { SetPasswordView, postNewPassword } = await import("./passwordReset");
const { VerifyEmailView, checkToken, verifyCopy } = __test;

function answer(status: number, body: unknown) {
  const spy = vi.fn(async (_url: string, _init?: RequestInit) => new Response(JSON.stringify(body), { status }));
  vi.stubGlobal("fetch", spy);
  return spy;
}

const view = (over: Partial<Parameters<typeof SetPasswordView>[0]>) =>
  renderToStaticMarkup(
    <SetPasswordView
      copy={verifyCopy}
      password=""
      error={null}
      done={false}
      submitting={false}
      onPassword={() => undefined}
      onSubmit={() => undefined}
      {...over}
    />,
  );

afterEach(() => vi.unstubAllGlobals());

describe("verify-email page", () => {
  it("checks the token with a GET only", async () => {
    const spy = answer(200, { password_required: true, expires_at: "2026-12-26T10:00:00Z" });
    expect(await checkToken("a b")).toBe("ready");
    expect(spy).toHaveBeenCalledTimes(1);
    expect(spy.mock.calls[0]?.[0]).toBe("http://test.invalid/v1/auth/verify?token=a%20b");
    expect(spy.mock.calls[0]?.[1]?.method).toBe("GET");
  });

  it("tells a dead link from a server that did not answer", async () => {
    for (const status of [400, 404, 410]) {
      answer(status, {});
      expect(await checkToken("t")).toBe("failed");
    }
    for (const status of [429, 503]) {
      answer(status, {});
      expect(await checkToken("t")).toBe("unavailable");
    }
    vi.stubGlobal("fetch", vi.fn(async () => Promise.reject(new TypeError("offline"))));
    expect(await checkToken("t")).toBe("unavailable");
  });

  it("asks for a password when the link works and does not say the address is confirmed", () => {
    const html = renderToStaticMarkup(<VerifyEmailView status="ready" token="tok" />);
    expect(html).toContain('type="password"');
    expect(html).toContain("Confirm and save password");
    expect(html).not.toContain(verifyCopy.done);
  });

  it("offers a new link when the link does not work", () => {
    const html = renderToStaticMarkup(<VerifyEmailView status="failed" token="tok" />);
    expect(html).toContain('role="alert"');
    expect(html).toContain('href="/password-reset"');
    expect(html).not.toContain('type="password"');
    expect(renderToStaticMarkup(<VerifyEmailView status="missing" token={undefined} />)).toContain("has no token");
    expect(renderToStaticMarkup(<VerifyEmailView status="unavailable" token="tok" />)).toContain("could not check");
  });

  it("posts the token with the password", async () => {
    const spy = answer(200, { user_id: "u" });
    expect(await postNewPassword("/v1/auth/verify", "tok", "my-password-1", verifyCopy.describeError)).toBeNull();
    expect(spy.mock.calls[0]?.[0]).toBe("http://test.invalid/v1/auth/verify");
    expect(spy.mock.calls[0]?.[1]?.method).toBe("POST");
    expect(JSON.parse(String(spy.mock.calls[0]?.[1]?.body))).toEqual({ token: "tok", new_password: "my-password-1" });
  });

  it("refuses a short password without a request and explains the server's refusals", async () => {
    const spy = answer(410, { error: { code: "auth.token_already_used", message: "used" } });
    expect(await postNewPassword("/v1/auth/verify", "tok", "short", verifyCopy.describeError)).toContain("8 characters");
    expect(spy).not.toHaveBeenCalled();
    expect(await postNewPassword("/v1/auth/verify", "tok", "my-password-1", verifyCopy.describeError)).toContain(
      "does not work any more",
    );
    answer(500, { error: { code: "internal.update_failed", message: "failed" } });
    expect(await postNewPassword("/v1/auth/verify", "tok", "my-password-1", verifyCopy.describeError)).toBe(
      "internal.update_failed: failed",
    );
  });

  it("shows the error and the success states of the form", () => {
    expect(view({ error: "Something is wrong" })).toContain("Something is wrong");
    const done = view({ done: true });
    expect(done).toContain(verifyCopy.done);
    expect(done).toContain('href="/login"');
    expect(done).not.toContain("<form");
  });
});
