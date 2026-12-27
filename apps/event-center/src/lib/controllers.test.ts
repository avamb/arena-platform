import { describe, expect, it } from "vitest";
import { createStanding, termEnd, whatsappShareUrl } from "@/lib/controllers";

describe("controller rules", () => {
  const now = new Date("2027-01-31T10:00:00Z");

  it("counts a term in months without jumping over a short month", () => {
    expect(termEnd("month", "", now)?.slice(0, 10)).toBe("2027-02-28");
    expect(termEnd("year", "", now)?.slice(0, 10)).toBe("2028-01-31");
    expect(termEnd("none", "", now)).toBeNull();
  });

  it("refuses an own date that is empty or over", () => {
    expect(termEnd("date", "", now)).toBeUndefined();
    expect(termEnd("date", "2027-01-30", now)).toBeUndefined();
    expect(termEnd("date", "2027-02-10", now)).toBeDefined();
  });

  it("sends a window only when there is an end", () => {
    expect(createStanding("Ana", null, now)).toEqual({ kind: "standing", controller_name: "Ana" });
    expect(createStanding("Ana", "2027-03-01T00:00:00.000Z", now).valid_from).toBe(now.toISOString());
  });

  it("puts the link on its own line of the WhatsApp text", () => {
    expect(decodeURIComponent(whatsappShareUrl("https://x/#A", "Hi"))).toBe("https://wa.me/?text=Hi\nhttps://x/#A");
  });
});
