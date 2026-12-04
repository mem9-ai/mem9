export const REPORT_PAGE_SIZE = 100;

// Preserve the existing full-history UI while bounding each backend request.
// An older server can ignore pagination during the staggered rollout.
export async function collectReportPages<T extends { report_id: number }>(
  fetchPage: (offset: number) => Promise<T[]>,
): Promise<T[]> {
  const reports = new Map<number, T>();
  for (let offset = 0; ; offset += REPORT_PAGE_SIZE) {
    const page = await fetchPage(offset);
    const previousSize = reports.size;
    for (const report of page) {
      if (!reports.has(report.report_id)) reports.set(report.report_id, report);
    }
    if (page.length !== REPORT_PAGE_SIZE || reports.size === previousSize) {
      return [...reports.values()];
    }
  }
}
