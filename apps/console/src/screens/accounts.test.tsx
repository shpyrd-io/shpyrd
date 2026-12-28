import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import type { Account, AccountBlock } from "@/api/types";
import { AccountSummary, BlockedAccounts } from "./accounts";

const state = vi.hoisted(() => ({ data: [] as AccountBlock[] }));
vi.mock("@tanstack/react-query", () => ({
  useQuery: () => ({ data: state.data }),
  useQueryClient: () => ({ invalidateQueries: vi.fn() }),
  useMutation: () => ({ mutate: vi.fn(), reset: vi.fn(), isPending: false }),
}));

const ana: Account = {
  issuer: "https://idp.example.test", connector: "company", subject: "user_1", email: "ana@example.test", blocked: false,
  workspaces: [
    { slug: "acme", name: "Acme", role: "owner", onlyOwner: true },
    { slug: "shared", name: "Shared", role: "member" },
  ],
};

describe("what an operator reads before blocking someone", () => {
  it("names the account and every workspace, and warns of the ones left without an owner", () => {
    const html = renderToStaticMarkup(<AccountSummary account={ana} />);
    expect(html).toContain("ana@example.test");
    expect(html).toContain("user_1");
    expect(html).toContain("(only owner)");
    expect(html).toContain("(member)");
    expect(html).toContain("Acme has no other owner and will keep running");
  });

  it("warns of none when each workspace has another owner", () => {
    const html = renderToStaticMarkup(<AccountSummary account={{ ...ana, workspaces: [ana.workspaces[1]] }} />);
    expect(html).not.toContain("no other owner");
  });
});

describe("the list of blocked accounts", () => {
  it("says who, why and by whom", () => {
    state.data = [{ id: "1", issuer: ana.issuer, connector: "company", subject: "user_1", email: ana.email, reason: "abuse", blockedBy: "op@example.test", createdAt: new Date().toISOString() }];
    const html = renderToStaticMarkup(<BlockedAccounts />);
    for (const words of ["ana@example.test", "user_1", "abuse", "by op@example.test", "Unblock"]) expect(html).toContain(words);
  });

  it("says when nobody is", () => {
    state.data = [];
    expect(renderToStaticMarkup(<BlockedAccounts />)).toContain("Nobody is blocked.");
  });
});
