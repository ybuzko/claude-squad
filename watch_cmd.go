package main

import (
	"claude-squad/log"
	"claude-squad/status"
	"claude-squad/watch"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// registerWatchFromHook adds a watch when a cs session drafted or posted a Slack
// message (see watch.FromHook). Called by `cs hook`; it never fails the hook.
func registerWatchFromHook(raw []byte, key string, now time.Time) {
	w := watch.FromHook(raw, key, now)
	if w == nil {
		return
	}
	log.Initialize(false)
	stored, added, err := watch.Add(*w, now)
	if err != nil {
		log.ErrorLog.Printf("%s: registering a Slack watch (%s): %v", w.Title, w.Source, err)
		return
	}
	if added {
		log.InfoLog.Printf("%s: watching %s for %s (watch %s, %s)", stored.Title, stored.Where(), phaseWhat(stored.Phase), stored.ID, stored.Source)
	} else {
		log.InfoLog.Printf("%s: watch %s already covers %s (%s); %s", stored.Title, stored.ID, stored.Where(), w.Source, map[string]string{watch.PhaseDraft: "now waiting for the newer draft"}[stored.Phase])
	}
}

func phaseWhat(phase string) string {
	if phase == watch.PhaseDraft {
		return "the draft to be posted, then replies"
	}
	return "replies"
}

var (
	watchNote    string
	watchSession string
	watchAll     bool
)

func addWatchCommands(root *cobra.Command) {
	watchCmd := &cobra.Command{
		Use:   "watch",
		Short: "Slack threads sessions wait on: the running cs wakes the session when someone replies",
	}

	addCmd := &cobra.Command{
		Use:   "add <slack message link>",
		Short: "Watch a Slack thread for replies on behalf of this session (or --session)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key := watchSession
			if key == "" {
				key = status.KeyFromEnv(os.Getenv)
			}
			if key == "" {
				return fmt.Errorf("not inside a cs session: pass --session <ticket id, or session-<title>>")
			}
			channel, ts, thread, err := watch.ParsePermalink(args[0])
			if err != nil {
				return err
			}
			now := time.Now()
			log.Initialize(false)
			w, added, err := watch.Add(watch.Watch{
				SessionKey: key, Title: watch.TitleForKey(key), Channel: channel, ThreadTS: thread,
				Phase: watch.PhaseReplies, AfterTS: ts, Link: strings.TrimSpace(args[0]), Note: watchNote, Source: "cs watch add",
			}, now)
			if err != nil {
				return err
			}
			if added {
				log.InfoLog.Printf("%s: watching %s for replies (watch %s, cs watch add)", w.Title, w.Where(), w.ID)
				fmt.Printf("watching for replies: watch %s, until %s\n", w.ID, w.ExpiresAt.Format("2006-01-02 15:04"))
			} else {
				fmt.Printf("already watched: watch %s\n", w.ID)
			}
			return nil
		},
	}
	addCmd.Flags().StringVar(&watchNote, "note", "", "What was asked, to tell real answers from noise")
	addCmd.Flags().StringVar(&watchSession, "session", "", "Session to wake (default: this session's CS_STATUS_KEY)")

	doneCmd := &cobra.Command{
		Use:   "done <watch id>",
		Short: "Stop watching: the question is answered",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key := status.KeyFromEnv(os.Getenv)
			log.Initialize(false)
			w, err := watch.End(args[0], key, watch.StateDone, "closed by the session", time.Now())
			if err != nil {
				return err
			}
			log.InfoLog.Printf("%s: watch %s on %s closed (cs watch done)", w.Title, w.ID, w.Where())
			fmt.Printf("watch %s closed\n", w.ID)
			return nil
		},
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List watches: active ones, or all with --all",
		RunE: func(cmd *cobra.Command, args []string) error {
			ws, err := watch.Load()
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tSESSION\tSTATE\tPHASE\tWHERE\tEXPIRES\tNOTE")
			for _, w := range ws {
				if !watchAll && !w.Active() {
					continue
				}
				state := w.State
				if w.Ended != "" {
					state += " (" + w.Ended + ")"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", w.ID, w.Title, state, w.Phase, w.Where(), w.ExpiresAt.Local().Format("01-02 15:04"), w.Note)
			}
			return tw.Flush()
		},
	}
	listCmd.Flags().BoolVar(&watchAll, "all", false, "Include closed, inactive and expired watches")

	watchCmd.AddCommand(addCmd, doneCmd, listCmd)
	root.AddCommand(watchCmd)
}
