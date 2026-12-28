package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/shpyrd-io/shpyrd/pkg/api"
	"github.com/shpyrd-io/shpyrd/pkg/store"
)

// shpyrd-ctl accounts: people across the platform, and who is blocked
// (shpyrd-spec-010).
func newAccountsCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "accounts",
		Short: "Find people across workspaces, and block them",
		Long: `An account is a person as their identity provider vouches for them, in
whatever workspaces they are. Blocking one ends what the person has open,
sessions and tokens included, and refuses their next sign-in everywhere.
It suspends no workspace.`,
	}
	cmd.AddCommand(newAccountsFindCmd(g), newAccountsBlockedCmd(g), newAccountsBlockCmd(g), newAccountsUnblockCmd(g))
	return cmd
}

// accountCall asks the server and decodes what it answers into out.
func accountCall(ctx context.Context, g *globalFlags, cmd *cobra.Command, method, path string, body, out any) error {
	ac, err := newAppClient(g, g.progress(cmd))
	if err != nil {
		return err
	}
	var raw []byte
	contentType := ""
	if body != nil {
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
		contentType = "application/json"
	}
	raw, err = serverRequest(ctx, ac.k, method, path, raw, contentType)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

func newAccountsFindCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "find <email|subject>",
		Short: "Whose account it is, and the workspaces they are in",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			list := []api.AccountView{}
			if err := accountCall(signalContext(), g, cmd, "GET", "api/cluster/accounts?q="+url.QueryEscape(args[0]), nil, &list); err != nil {
				return err
			}
			return g.print(cmd, list, func(out io.Writer) { printAccounts(out, list) })
		},
	}
}

func printAccounts(out io.Writer, list []api.AccountView) {
	if len(list) == 0 {
		fmt.Fprintln(out, "Nobody has signed in with that.")
		return
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SUBJECT\tCONNECTOR\tEMAIL\tBLOCKED\tWORKSPACES")
	for _, a := range list {
		blocked := "no"
		if a.Blocked {
			blocked = "yes"
		}
		in := []string{}
		for _, ws := range a.Workspaces {
			s := ws.Slug + " (" + firstNonEmpty(ws.Role, "no role") + ")"
			if ws.OnlyOwner {
				s = ws.Slug + " (only owner)"
			}
			in = append(in, s)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", a.Subject, firstNonEmpty(a.Connector, "-"), firstNonEmpty(a.Email, "-"), blocked, firstNonEmpty(strings.Join(in, ", "), "-"))
	}
	w.Flush()
}

func newAccountsBlockedCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "blocked",
		Short: "List the blocked accounts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			list := []store.AccountBlock{}
			if err := accountCall(signalContext(), g, cmd, "GET", "api/cluster/account-blocks", nil, &list); err != nil {
				return err
			}
			return g.print(cmd, list, func(out io.Writer) {
				if len(list) == 0 {
					fmt.Fprintln(out, "No account is blocked.")
					return
				}
				w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
				fmt.Fprintln(w, "SUBJECT\tCONNECTOR\tEMAIL\tSINCE\tBY\tREASON")
				for _, b := range list {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", b.Subject, firstNonEmpty(b.Connector, "-"), firstNonEmpty(b.Email, "-"), b.CreatedAt.Format("2006-01-02 15:04"), firstNonEmpty(b.BlockedBy, "-"), b.Reason)
				}
				w.Flush()
			})
		},
	}
}

func newAccountsBlockCmd(g *globalFlags) *cobra.Command {
	var reason, connector string
	cmd := &cobra.Command{
		Use:   "block <email|subject> --reason <why>",
		Short: "End a person's access everywhere",
		Long: `Block the account of someone who has signed in. Their sessions, API tokens,
CLI credentials and assistant connections are deleted, and do not come back
with an unblock. Workspaces they own keep running.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, list := signalContext(), []api.AccountView{}
			if err := accountCall(ctx, g, cmd, "GET", "api/cluster/accounts?q="+url.QueryEscape(args[0]), nil, &list); err != nil {
				return err
			}
			if cmd.Flags().Changed("connector") {
				list = slices.DeleteFunc(list, func(a api.AccountView) bool { return a.Connector != connector })
			}
			switch len(list) {
			case 0:
				return fmt.Errorf("nobody has signed in with %q", args[0])
			case 1:
			default:
				return fmt.Errorf("%d accounts match %q: name one by its subject, and --connector when that is the same (shpyrd-ctl accounts find %s)", len(list), args[0], args[0])
			}
			a := list[0]
			body := store.AccountBlock{Account: a.Account, Email: a.Email, Reason: reason}
			var b store.AccountBlock
			if err := accountCall(ctx, g, cmd, "POST", "api/cluster/account-blocks", body, &b); err != nil {
				return err
			}
			return g.print(cmd, b, func(w io.Writer) {
				fmt.Fprintf(w, "%s is blocked everywhere.\n", firstNonEmpty(b.Email, b.Subject))
				for _, ws := range a.Workspaces {
					if ws.OnlyOwner && ws.Status == store.WorkspaceActive {
						fmt.Fprintf(w, "Workspace %s has no other owner and keeps running.\n", ws.Slug)
					}
				}
			})
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "why, for the list and the audit trail")
	cmd.Flags().StringVar(&connector, "connector", "", connectorHelp)
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

const connectorHelp = "the account's connector, when two accounts have one subject"

func newAccountsUnblockCmd(g *globalFlags) *cobra.Command {
	var connector string
	cmd := &cobra.Command{
		Use:   "unblock <email|subject>",
		Short: "Let a blocked person sign in again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, list := signalContext(), []store.AccountBlock{}
			if err := accountCall(ctx, g, cmd, "GET", "api/cluster/account-blocks", nil, &list); err != nil {
				return err
			}
			if cmd.Flags().Changed("connector") {
				list = slices.DeleteFunc(list, func(b store.AccountBlock) bool { return b.Connector != connector })
			}
			b, err := blockNamed(list, args[0])
			if err != nil {
				return err
			}
			if err := accountCall(ctx, g, cmd, "DELETE", "api/cluster/account-blocks/"+url.PathEscape(b.ID), nil, nil); err != nil {
				return err
			}
			return g.print(cmd, map[string]string{"unblocked": b.Subject}, func(w io.Writer) {
				fmt.Fprintf(w, "%s may sign in again.\n", firstNonEmpty(b.Email, b.Subject))
			})
		},
	}
	cmd.Flags().StringVar(&connector, "connector", "", connectorHelp)
	return cmd
}

// blockNamed is the one block of a subject, or of an email when only one
// has it.
func blockNamed(list []store.AccountBlock, key string) (*store.AccountBlock, error) {
	var found *store.AccountBlock
	for i, b := range list {
		if b.Subject == key || strings.EqualFold(b.Email, key) {
			if found != nil {
				return nil, errors.New("several blocked accounts match: name one by its subject, and --connector when that is the same (shpyrd-ctl accounts blocked)")
			}
			found = &list[i]
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%q is not blocked", key)
	}
	return found, nil
}
