import { describe, expect, it } from "vitest";
import type { ShopCounterPromo } from "@/lib/api/types";
import {
  bytesToBase64, codesRequest, counterCreateRequest, counterDraftOf, counterLowStock, counterMoves, counterNoCodes,
  counterPatchRequest, emptyCounterDraft, MAX_UPLOAD_BYTES,
} from "@/lib/counterPromo";

const promo = (change: Partial<ShopCounterPromo> = {}): ShopCounterPromo => ({
  id: "p", name: "Spring", partner_name: "Partner", partner_url: null, conditions_text: "Show the code", valid_from: null, valid_until: null,
  status: "draft", effective_status: "draft", excluded_batch_ids: [], code_count: 0, issued_count: 0, free_count: 0,
  created_at: "2026-12-01T00:00:00Z", updated_at: "2026-12-01T00:00:00Z", ...change,
});

describe("counter promo form", () => {
  const draft = { ...emptyCounterDraft(), name: " Spring ", partner: " Partner ", conditions: " Show it " };

  it("builds a create request on the shop's wall clock", () => {
    const built = counterCreateRequest({ ...draft, until: "2027-01-10T20:00", excluded: ["b1"] }, "Europe/Madrid");
    expect(built.body).toMatchObject({ name: "Spring", partner_name: "Partner", conditions_text: "Show it", valid_until: "2027-01-10T19:00:00Z", excluded_batch_ids: ["b1"] });
    expect(built.body && "valid_from" in built.body).toBe(false);
  });

  it("refuses an empty name or partner, long conditions and a backwards period", () => {
    expect(counterCreateRequest({ ...draft, name: " " }, "UTC").problem).toBe("nameError");
    expect(counterCreateRequest({ ...draft, partner: "" }, "UTC").problem).toBe("partnerError");
    expect(counterCreateRequest({ ...draft, conditions: "x".repeat(1001) }, "UTC").problem).toBe("conditionsError");
    expect(counterCreateRequest({ ...draft, from: "2027-02-01T10:00", until: "2027-01-01T10:00" }, "UTC").problem).toBe("dateError");
  });

  it("sends the partner's site only when given and checks it starts with http(s)://", () => {
    expect(counterCreateRequest(draft, "UTC").body).not.toHaveProperty("partner_url");
    expect(counterCreateRequest({ ...draft, partnerUrl: " https://partner.example " }, "UTC").body).toMatchObject({ partner_url: "https://partner.example" });
    for (const bad of ["partner.example", "ftp://x.example", "javascript:alert(1)", "https://a b", "https://" + "a".repeat(500)]) {
      expect(counterCreateRequest({ ...draft, partnerUrl: bad }, "UTC").problem).toBe("partnerUrlError");
    }
    expect(counterPatchRequest({ ...draft, partnerUrl: "" }, "UTC").body).toMatchObject({ partner_url: null });
    expect(counterDraftOf(promo({ partner_url: "https://p.example" }), "UTC").partnerUrl).toBe("https://p.example");
    expect(counterDraftOf(promo(), "UTC").partnerUrl).toBe("");
  });

  it("clears an emptied date on a change and reads a stored promo back", () => {
    const stored = promo({ valid_until: "2027-01-10T19:00:00Z", excluded_batch_ids: ["b1"] });
    const back = counterDraftOf(stored, "Europe/Madrid");
    expect(back).toMatchObject({ name: "Spring", partner: "Partner", until: "2027-01-10T20:00", excluded: ["b1"] });
    const patch = counterPatchRequest({ ...back, until: "" }, "Europe/Madrid");
    expect(patch.body).toMatchObject({ valid_from: null, valid_until: null, excluded_batch_ids: ["b1"] });
  });
});

describe("counter promo status and stock", () => {
  it("offers the right status moves", () => {
    expect(counterMoves(promo({ status: "draft" }))).toEqual(["active", "ended"]);
    expect(counterMoves(promo({ status: "active" }))).toEqual(["paused", "ended"]);
    expect(counterMoves(promo({ status: "paused" }))).toEqual(["active", "ended"]);
    expect(counterMoves(promo({ status: "ended" }))).toEqual([]);
  });

  it("warns at ten percent or less, and when empty", () => {
    expect(counterLowStock(promo({ code_count: 100, free_count: 11 }))).toBe(false);
    expect(counterLowStock(promo({ code_count: 100, free_count: 10 }))).toBe(true);
    expect(counterLowStock(promo({ code_count: 100, free_count: 0 }))).toBe(true);
    expect(counterLowStock(promo({ code_count: 0, free_count: 0 }))).toBe(false);
    expect(counterNoCodes(promo({ code_count: 0, status: "active" }))).toBe(true);
    expect(counterNoCodes(promo({ code_count: 5, status: "active" }))).toBe(false);
  });
});

describe("codes upload", () => {
  it("sends pasted text or a file as base64, and refuses nothing or too much", () => {
    expect(codesRequest({ kind: "text", text: "A1\nB2" }).body).toEqual({ text: "A1\nB2" });
    expect(codesRequest({ kind: "file", name: "c.csv", base64: "QQ==", bytes: 1 }).body).toEqual({ file_base64: "QQ==" });
    expect(codesRequest(null).problem).toBe("empty");
    expect(codesRequest({ kind: "text", text: "  \n" }).problem).toBe("empty");
    expect(codesRequest({ kind: "file", name: "c.csv", base64: "", bytes: 0 }).problem).toBe("empty");
    expect(codesRequest({ kind: "file", name: "c.csv", base64: "QQ==", bytes: MAX_UPLOAD_BYTES + 1 }).problem).toBe("tooBig");
  });

  it("encodes bytes, even a big file, without overflowing the stack", () => {
    expect(bytesToBase64(new Uint8Array([0xff, 0xfe, 0x41]))).toBe("//5B");
    expect(bytesToBase64(new Uint8Array(200_000)).length).toBeGreaterThan(260_000);
  });
});
