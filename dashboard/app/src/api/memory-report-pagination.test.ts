import { describe, expect, it, vi } from "vitest";

import { collectReportPages } from "./memory-report-pagination";

const rows = (start: number, count: number) => Array.from({ length: count }, (_, i) => ({ report_id: start + i }));

describe("report pagination compatibility", () => {
  it("retains history beyond the first page", async () => {
    const fetch = vi.fn(async (offset: number) => rows(offset, offset === 200 ? 3 : 100));
    const reports = await collectReportPages(fetch);
    expect(reports).toHaveLength(203);
    expect(fetch.mock.calls).toEqual([[0], [100], [200]]);
    expect(reports[reports.length - 1]?.report_id).toBe(202);
  });
  it("deduplicates overlapping pages when new reports arrive", async () => {
    const fetch = vi.fn(async (offset: number) => offset === 0 ? rows(0, 100) : rows(99, 2));
    expect(await collectReportPages(fetch)).toHaveLength(101);
  });
  it("supports an older unpaginated server with more than one page", async () => {
    const fetch = vi.fn(async () => rows(0, 137));
    expect(await collectReportPages(fetch)).toHaveLength(137);
    expect(fetch).toHaveBeenCalledTimes(1);
  });
  it("stops when an older server repeats exactly one full page", async () => {
    const fetch = vi.fn(async () => rows(0, 100));
    expect(await collectReportPages(fetch)).toHaveLength(100);
    expect(fetch).toHaveBeenCalledTimes(2);
  });
  it("propagates later-page failures instead of silently showing truncated history", async () => {
    const fetch = vi.fn().mockResolvedValueOnce(rows(0, 100)).mockRejectedValueOnce(new Error("offline"));
    await expect(collectReportPages(fetch)).rejects.toThrow("offline");
  });
});
