import { fireEvent, render, screen } from "@testing-library/react";
import type { TFunction } from "i18next";
import { describe, expect, it, vi } from "vitest";
import { HttpError } from "@/api/http-error";
import { ImportDialog } from "./import-dialog";

async function importWith(error: Error) {
  render(
    <ImportDialog
      open
      onOpenChange={vi.fn()}
      onImport={vi.fn().mockRejectedValue(error)}
      onViewHistory={vi.fn()}
      loading={false}
      t={((key: string) => key) as unknown as TFunction}
    />,
  );
  const input = document.querySelector<HTMLInputElement>('input[type="file"]')!;
  fireEvent.change(input, { target: { files: [new File(["{}"], "a.json")] } });
  fireEvent.click(screen.getByRole("button", { name: "import.button" }));
}

describe("ImportDialog", () => {
  it("shows why the server refused the file", async () => {
    await importWith(new HttpError("file: has 10001 memories, the limit is 10000", 400));
    expect(await screen.findByText(/has 10001 memories/)).toBeTruthy();
  });

  it("does not show internal errors", async () => {
    await importWith(new HttpError("internal server error", 500));
    expect(await screen.findByText("import.error_upload")).toBeTruthy();
  });
});
