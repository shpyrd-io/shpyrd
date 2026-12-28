"use client";

import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Ban } from "lucide-react";
import { toast } from "sonner";
import { Badge } from "@shpyrd/ui/components/badge";
import { Button } from "@shpyrd/ui/components/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@shpyrd/ui/components/card";
import { ConfirmDialog } from "@shpyrd/ui/components/confirm-dialog";
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "@shpyrd/ui/components/dialog";
import { Field } from "@shpyrd/ui/components/field";
import { InlineCode } from "@shpyrd/ui/components/inline-code";
import { Input } from "@shpyrd/ui/components/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@shpyrd/ui/components/table";
import { api } from "@/api/api";
import type { Account, AccountBlock } from "@/api/types";
import { ago, Failed, Loading } from "./shared";

// Who is blocked across the platform (shpyrd-spec-010).
export function BlockedAccounts() {
  const queries = useQueryClient();
  const blocks = useQuery({ queryKey: ["account-blocks"], queryFn: api.accountBlocks });
  const refresh = () => queries.invalidateQueries({ queryKey: ["account-blocks"] });
  const unblock = useMutation({
    mutationFn: (b: AccountBlock) => api.unblockAccount(b.id),
    onSuccess: (_, b) => {
      toast.success(`${b.email || b.subject} may sign in again`);
      refresh();
    },
    onError: (e: Error) => toast.error(e.message),
  });
  return (
    <Card>
      <CardHeader>
        <CardTitle>Blocked accounts</CardTitle>
        <CardDescription>
          People with no access to any workspace or to this console. A block ends what they have open, tokens included, and suspends no workspace. Also from the CLI: <InlineCode>shpyrd-ctl accounts block</InlineCode>.
        </CardDescription>
        <CardAction>
          <BlockDialog onDone={refresh} />
        </CardAction>
      </CardHeader>
      <CardContent>
        {blocks.isLoading ? (
          <Loading />
        ) : blocks.error ? (
          <Failed what="the blocked accounts" error={blocks.error} />
        ) : (blocks.data ?? []).length === 0 ? (
          <p className="text-sm text-muted-foreground">Nobody is blocked.</p>
        ) : (
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>Account</TableHead>
                <TableHead>Reason</TableHead>
                <TableHead>Blocked</TableHead>
                <TableHead className="text-right" />
              </TableRow>
            </TableHeader>
            <TableBody>
              {blocks.data!.map((b) => (
                <TableRow key={b.id}>
                  <TableCell>
                    <div className="font-medium">{b.email || b.subject}</div>
                    {b.email && <div className="text-xs text-muted-foreground">{b.subject}</div>}
                  </TableCell>
                  <TableCell>{b.reason}</TableCell>
                  <TableCell className="text-xs text-muted-foreground">
                    {ago(b.createdAt)}
                    {b.blockedBy ? ` by ${b.blockedBy}` : ""}
                  </TableCell>
                  <TableCell className="text-right">
                    <ConfirmDialog
                      trigger={<Button variant="outline" size="sm">Unblock</Button>}
                      title={`Unblock ${b.email || b.subject}?`}
                      description="They may sign in again, with the roles they had. Their old sessions and tokens do not come back."
                      action="Unblock"
                      onConfirm={() => unblock.mutate(b)}
                    />
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </CardContent>
    </Card>
  );
}

// Whose account it is, by where they are: what an operator reads before
// blocking it.
export function AccountSummary({ account }: { account: Account }) {
  const alone = account.workspaces.filter((w) => w.onlyOwner);
  return (
    <div className="grid gap-2 text-sm">
      <div>
        <div className="font-medium">
          {account.email || account.subject} {account.blocked && <Badge variant="outline">blocked</Badge>}
        </div>
        <div className="text-xs text-muted-foreground">
          {account.subject}
          {account.connector ? `, through ${account.connector}` : ""}
          {account.console ? ", known at the console" : ""}
        </div>
      </div>
      {account.workspaces.length === 0 ? (
        <p className="text-muted-foreground">In no workspace.</p>
      ) : (
        <ul className="grid gap-1">
          {account.workspaces.map((w) => (
            <li key={w.slug}>
              {w.name || w.slug} <span className="text-muted-foreground">({w.onlyOwner ? "only owner" : w.role || "no role"})</span>
            </li>
          ))}
        </ul>
      )}
      {alone.length > 0 && (
        <p className="text-muted-foreground">
          {alone.map((w) => w.name || w.slug).join(", ")} {alone.length === 1 ? "has" : "have"} no other owner and will keep running. Suspend {alone.length === 1 ? "it" : "them"} under Workspaces if {alone.length === 1 ? "it" : "they"} should stop too.
        </p>
      )}
    </div>
  );
}

function BlockDialog({ onDone }: { onDone: () => void }) {
  const [open, setOpen] = useState(false);
  const [who, setWho] = useState("");
  const [reason, setReason] = useState("");
  const [picked, setPicked] = useState<Account | null>(null);
  const find = useMutation({
    mutationFn: () => api.findAccounts(who.trim()),
    onSuccess: (list) => setPicked(list.length === 1 ? list[0] : null),
    onError: (e: Error) => toast.error(e.message),
  });
  const reset = () => {
    setWho("");
    setReason("");
    setPicked(null);
    find.reset();
  };
  const block = useMutation({
    mutationFn: (a: Account) => api.blockAccount({ issuer: a.issuer, connector: a.connector, subject: a.subject, email: a.email, reason: reason.trim() }),
    onSuccess: (b) => {
      toast.success(`${b.email || b.subject} is blocked everywhere`);
      setOpen(false);
      reset();
      onDone();
    },
    onError: (e: Error) => toast.error(e.message),
  });
  const found = find.data;
  const ready = !!picked && !picked.blocked && !!reason.trim();
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => {
        setOpen(o);
        if (!o) reset();
      }}
    >
      <DialogTrigger asChild>
        <Button size="sm" icon={<Ban />}>
          Block someone
        </Button>
      </DialogTrigger>
      <DialogContent>
        <DialogHeader divider>
          <DialogTitle>Block someone</DialogTitle>
          <DialogDescription>Find the person by email, or by the subject their identity provider gives them.</DialogDescription>
        </DialogHeader>
        <form
          className="grid gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            if (!found) find.mutate();
            else if (ready) block.mutate(picked);
          }}
        >
          <Field label="Email or subject">
            <Input
              name="who"
              autoComplete="off"
              value={who}
              onChange={(e) => {
                setWho(e.target.value);
                setPicked(null);
                find.reset();
              }}
            />
          </Field>
          {found && found.length === 0 && <p className="text-sm text-muted-foreground">Nobody has signed in with that.</p>}
          {found && found.length > 1 && !picked && (
            <div className="grid gap-2">
              <p className="text-sm text-muted-foreground">Several accounts match. Pick one.</p>
              {found.map((a) => (
                <Button key={`${a.issuer} ${a.connector} ${a.subject}`} type="button" variant="outline" onClick={() => setPicked(a)}>
                  {a.email || a.subject} ({a.workspaces.map((w) => w.slug).join(", ") || "no workspace"})
                </Button>
              ))}
            </div>
          )}
          {picked && <AccountSummary account={picked} />}
          {picked && !picked.blocked && (
            <Field label="Reason">
              <Input name="reason" maxLength={500} value={reason} onChange={(e) => setReason(e.target.value)} />
            </Field>
          )}
          <DialogFooter>
            <DialogClose asChild>
              <Button type="button" variant="outline">
                Cancel
              </Button>
            </DialogClose>
            {found ? (
              <Button type="submit" variant="destructive" disabled={!ready || block.isPending}>
                Block
              </Button>
            ) : (
              <Button type="submit" disabled={!who.trim() || find.isPending}>
                Find
              </Button>
            )}
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}
