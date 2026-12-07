/**
 * The "Invite or add member" dialog: a submit with a missing choice shows an
 * error and sends nothing. The admin-web Vitest environment is Node-only (no
 * jsdom), so the dialog is driven during a server render: React re-runs a
 * component that sets its own state while rendering, which lets each step
 * below call a real onChange / onSubmit handler of the previous pass.
 */
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createElement, isValidElement, useState, type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { authedFetch } from "@/lib/api/client";
import { AddMemberDialog } from "@/routes/organizations";

vi.mock("@/lib/api/client", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/lib/api/client")>()),
  authedFetch: vi.fn(() => new Promise(() => undefined)),
}));

type Props = Record<string, unknown> & { children?: ReactNode };
type Step = (tree: ReactNode) => void;

function find(node: ReactNode, match: (p: Props, type: unknown) => boolean): Props | null {
  if (Array.isArray(node)) {
    for (const child of node) {
      const hit = find(child, match);
      if (hit !== null) return hit;
    }
    return null;
  }
  if (!isValidElement(node)) return null;
  const el = node as ReactElement<Props>;
  return match(el.props, el.type) ? el.props : find(el.props.children, match);
}

function change(testId: string, value: string): Step {
  return (tree) => {
    const props = find(tree, (p) => p["data-testid"] === testId);
    if (props === null) throw new Error(`no element ${testId}`);
    (props.onChange as (e: unknown) => void)({ target: { value } });
  };
}

const submit: Step = (tree) => {
  const form = find(tree, (_p, type) => type === "form");
  if (form === null) throw new Error("no form");
  (form.onSubmit as (e: unknown) => void)({ preventDefault: () => undefined });
};

function run(steps: readonly Step[]): string {
  function Harness() {
    const [done, setDone] = useState(0);
    const tree = AddMemberDialog({ orgId: "o1", onClose: () => undefined, onCreated: () => undefined });
    const step = steps[done];
    if (step !== undefined) {
      step(tree);
      setDone(done + 1);
    }
    return tree;
  }
  return renderToStaticMarkup(
    createElement(QueryClientProvider, { client: new QueryClient() }, createElement(Harness)),
  );
}

const email = change("orgs-drawer-users-add-user", "op@example.com");
const sendBot = change("orgs-drawer-users-add-send", "bot");
const english = change("orgs-drawer-users-add-bot-locale", "en");

const LOCALE_ERROR = "Select the language of the bot e-mail.";
const SEND_ERROR = "Select what to send.";

describe("AddMemberDialog submit", () => {
  beforeEach(() => {
    vi.mocked(authedFetch).mockClear();
  });

  it("marks the required fields, keeps the button enabled and shows no error at first", () => {
    const html = run([email, sendBot]);
    expect(html).toContain("User ID or e-mail (required)");
    expect(html).toContain("What to send (required)");
    expect(html).toContain("Language of the bot e-mail (required)");
    expect(html).not.toContain('role="alert"');
    expect(html).not.toContain("disabled");
  });

  it("an empty form shows the user field error and sends nothing", async () => {
    const html = run([submit]);
    expect(html).toContain("Enter a user_id (UUID) or an e-mail address");
    await Promise.resolve();
    expect(authedFetch).not.toHaveBeenCalled();
  });

  it("without a choice of what to send shows its error and sends nothing", async () => {
    const html = run([email, submit]);
    expect(html).toContain(SEND_ERROR);
    await Promise.resolve();
    expect(authedFetch).not.toHaveBeenCalled();
  });

  it("without a language shows its error and sends nothing", async () => {
    const html = run([email, sendBot, submit]);
    expect(html).toContain(LOCALE_ERROR);
    expect(html).toContain('role="alert"');
    expect(html).not.toContain(SEND_ERROR);
    await new Promise((resolve) => setTimeout(resolve, 0));
    expect(authedFetch).not.toHaveBeenCalled();
  });

  it("the error goes away once fixed and the submit then sends the request", async () => {
    const html = run([email, sendBot, submit, english]);
    expect(html).not.toContain(LOCALE_ERROR);

    run([email, sendBot, english, submit]);
    await vi.waitFor(() => expect(authedFetch).toHaveBeenCalledTimes(1));
  });
});
