// Copyright 2026 nexus-gateway contributors
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { screen, within } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { ConnectorItem } from "@/lib/api";
import { renderWithIntl } from "@/lib/i18n/test-utils";
import { ToastProvider } from "@/components/toast";
import { ConnectorTable } from "./connector-table";

// Renders the table through @tanstack/react-table, so a breaking change in the
// table library (e.g. a major upgrade) shows up here rather than only at runtime.
const rows: ConnectorItem[] = [
  { id: "mqtt-01", image: "ghcr.io/acme/mqtt:1.4.2", running: true },
  { id: "opcua-01", image: "ghcr.io/acme/opcua:2.0.0", running: false },
];

function renderTable(data: ConnectorItem[]) {
  return renderWithIntl(
    <ToastProvider>
      <ConnectorTable data={data} isOperator={false} onRefresh={vi.fn()} />
    </ToastProvider>,
  );
}

describe("ConnectorTable", () => {
  it("renders a header row and one row per connector, in column order", () => {
    renderTable(rows);
    const headers = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(headers).toEqual(["ID", "Image / Digest", "Status", "Actions"]);

    const bodyRows = screen.getAllByRole("row").slice(1);
    expect(bodyRows).toHaveLength(2);
    expect(within(bodyRows[0]).getAllByRole("cell")[0].textContent).toBe("mqtt-01");
    expect(within(bodyRows[1]).getAllByRole("cell")[0].textContent).toBe("opcua-01");
    expect(bodyRows[0].textContent).toContain("Running");
    expect(bodyRows[1].textContent).toContain("Stopped");
  });

  it("shows the empty message when there are no connectors", () => {
    renderTable([]);
    expect(screen.getByText("No connectors registered")).toBeTruthy();
  });
});
