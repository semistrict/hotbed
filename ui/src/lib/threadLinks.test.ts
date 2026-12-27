import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { openD7Thread } from "./threadLinks";

const href = "https://team.d7.semistrict.com/new%20machine/mcp%3Alaunch%3Anew";
const desktop = "dockyard7://threads/new%20machine/mcp%3Alaunch%3Anew";

function click(url = href, extra = {}) {
  const preventDefault = vi.fn();
  openD7Thread({
    currentTarget: { href: url }, button: 0, preventDefault, defaultPrevented: false,
    metaKey: false, ctrlKey: false, shiftKey: false, altKey: false, ...extra,
  });
  return preventDefault;
}

describe("Open in D7", () => {
  const assign = vi.fn();
  const replace = vi.fn();
  const open = vi.fn();
  beforeEach(() => {
    vi.useFakeTimers();
    vi.stubGlobal("navigator", { userAgent: "Desktop" });
    vi.stubGlobal("document", new EventTarget());
    vi.stubGlobal("window", Object.assign(new EventTarget(), {
      location: { assign }, open, setTimeout, clearTimeout,
    }));
    open.mockReturnValue({ location: { replace } });
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
    vi.resetAllMocks();
  });

  it.each([href, "https://d7.semistrict.com/threads/new%20machine/mcp:launch:new"])(
    "opens the resolved destination from %s and cancels the web fallback on app switch",
    (url) => {
      expect(click(url)).toHaveBeenCalledOnce();
      expect(assign).toHaveBeenCalledWith(desktop);
      window.dispatchEvent(new Event("blur"));
      window.dispatchEvent(new Event("focus"));
      vi.runAllTimers();
      expect(open).not.toHaveBeenCalled();
    },
  );

  it("keeps the exact HTTPS fallback if the app is absent", () => {
    click();
    expect(open).not.toHaveBeenCalled();
    vi.runAllTimers();
    expect(replace).toHaveBeenCalledExactlyOnceWith(href);
  });

  it("still opens the web conversation when the fallback tab is blocked", () => {
    open.mockReturnValue(null);
    click();
    vi.runAllTimers();
    expect(assign.mock.calls).toEqual([[desktop], [href]]);
  });

  it("leaves the anchor alone if the browser rejects the app launch", () => {
    assign.mockImplementationOnce(() => { throw new Error("blocked"); });
    expect(click()).not.toHaveBeenCalled();
    vi.runAllTimers();
    expect(open).not.toHaveBeenCalled();
  });

  it("leaves modified clicks, mobile, legacy and non-thread URLs alone", () => {
    for (const extra of [{ button: 1 }, { ctrlKey: true }, { metaKey: true }, { shiftKey: true }, { altKey: true }]) {
      expect(click(href, extra)).not.toHaveBeenCalled();
    }
    for (const url of ["https://app.t3.codes/threads/e/t", "https://faked7.semistrict.com/e/t",
      "https://d7.semistrict.com/api/v1/links/l/approve", "https://d7.semistrict.com/e/%zz"]) {
      expect(click(url)).not.toHaveBeenCalled();
    }
    vi.stubGlobal("navigator", { userAgent: "iPhone" });
    expect(click()).not.toHaveBeenCalled();
    expect(assign).not.toHaveBeenCalled();
  });
});
