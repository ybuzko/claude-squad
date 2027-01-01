package main

import (
	"bytes"
	"claude-squad/app"
	cmd2 "claude-squad/cmd"
	"claude-squad/config"
	"claude-squad/daemon"
	"claude-squad/linear"
	"claude-squad/log"
	"claude-squad/session"
	"claude-squad/session/git"
	"claude-squad/session/tmux"
	"claude-squad/status"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var (
	version     = "1.0.20"
	programFlag string
	autoYesFlag bool
	daemonFlag  bool
	linearFlag  bool
	reviewsFlag bool
	binName     string
	rootCmd     = &cobra.Command{
		Use:   "claude-squad",
		Short: "Claude Squad - Manage multiple AI agents like Claude Code, Aider, Codex, and Amp.",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			log.Initialize(daemonFlag)
			defer log.Close()

			if daemonFlag {
				cfg := config.LoadConfig()
				err := daemon.RunDaemon(cfg)
				log.ErrorLog.Printf("failed to start daemon %v", err)
				return err
			}

			cfg := config.LoadConfig()
			linearEnabled := cfg.Linear.Enabled || linearFlag

			if linearEnabled && cfg.Spawn.RepoPath != "" {
				// Linear mode creates every worktree from spawn.repo_path, so the current
				// directory does not matter.
				if !git.IsGitRepo(cfg.Spawn.RepoPath) {
					return fmt.Errorf("error: spawn.repo_path %q is not a git repository", cfg.Spawn.RepoPath)
				}
			} else {
				// Check if we're in a git repository
				currentDir, err := filepath.Abs(".")
				if err != nil {
					return fmt.Errorf("failed to get current directory: %w", err)
				}

				if !git.IsGitRepo(currentDir) {
					return fmt.Errorf("error: %s must be run from within a git repository", binName)
				}
			}

			// Program flag overrides config
			program := cfg.GetProgram()
			if programFlag != "" {
				program = programFlag
			}
			// AutoYes flag overrides config
			autoYes := cfg.AutoYes
			if autoYesFlag {
				autoYes = true
			}
			if autoYes {
				defer func() {
					if err := daemon.LaunchDaemon(); err != nil {
						log.ErrorLog.Printf("failed to launch daemon: %v", err)
					}
				}()
			}
			// Kill any daemon that's running.
			if err := daemon.StopDaemon(); err != nil {
				log.ErrorLog.Printf("failed to stop daemon: %v", err)
			}

			log.InfoLog.Printf("cs %s started (pid %d, linear %v)", version, os.Getpid(), linearEnabled)
			err := app.Run(ctx, program, autoYes, linearFlag)
			log.InfoLog.Printf("cs exited (pid %d)", os.Getpid())
			fmt.Println("log: " + log.FileFor(time.Now()))
			return err
		},
	}

	hookCmd = &cobra.Command{
		Use:   "hook",
		Short: "Claude Code hook: record the status of the cs session in $CS_STATUS_KEY (reads the hook payload from stdin)",
		RunE: func(cmd *cobra.Command, args []string) error {
			// A hook must never fail the tool call it reports on: errors go to the log.
			raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
			if err != nil {
				return nil
			}
			key, now := status.KeyFromEnv(os.Getenv), time.Now()
			if err := status.HandleHook(bytes.NewReader(raw), key, now); err != nil {
				log.Initialize(false)
				log.ErrorLog.Printf("cs hook (%s): %v", key, err)
			}
			registerWatchFromHook(raw, key, now)
			return nil
		},
	}

	sendCmd = &cobra.Command{
		Use:   "send <session title or ticket id> [message]",
		Short: "Queue a prompt for a session; the running cs resumes it if paused and types the prompt in (message from stdin when omitted). A message already queued is never replaced without --force",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if sendShow || sendCancel {
				if len(args) != 1 {
					return fmt.Errorf("--show and --cancel take only the session name")
				}
				var q *app.QueuedMessage
				var err error
				if sendCancel {
					q, err = app.CancelQueued(args[0])
				} else {
					q, err = app.QueuedFor(args[0])
				}
				if err != nil {
					return err
				}
				if q == nil {
					fmt.Println("no message queued for", args[0])
					return nil
				}
				if sendCancel {
					log.Initialize(false)
					by := status.KeyFromEnv(os.Getenv)
					if by == "" {
						by = "terminal"
					}
					log.InfoLog.Printf("cs send: %s cancelled the message %s queued for %s", by, q.From, args[0])
					fmt.Printf("cancelled the message from %s, queued %s:\n\n%s\n", q.From, q.QueuedAt.Format(time.RFC3339), q.Text)
					return nil
				}
				fmt.Printf("queued by %s at %s (%s):\n\n%s\n", q.From, q.QueuedAt.Format(time.RFC3339), q.Path, q.Text)
				return nil
			}
			if len(args) == 1 && !sendHasStdin() {
				return fmt.Errorf("no message: pass it after the session name or on stdin")
			}
			msg := strings.Join(args[1:], " ")
			if len(args) == 1 {
				in, err := io.ReadAll(os.Stdin)
				if err != nil {
					return err
				}
				msg = string(in)
			}
			log.Initialize(false)
			from := status.KeyFromEnv(os.Getenv)
			if from == "" {
				from = "terminal"
			}
			path, err := app.QueueMessage(args[0], msg, from, sendForce)
			if err != nil {
				var queued *app.QueuedError
				if errors.As(err, &queued) {
					log.InfoLog.Printf("cs send: refused a message for %s from %s: one from %s is already queued", args[0], from, queued.Existing.From)
				}
				return err
			}
			// The message itself goes into the session's transcript once delivered.
			log.InfoLog.Printf("cs send: queued %s (%d chars) from %s%s", filepath.Base(path), len(msg), from, map[bool]string{true: ", replacing any waiting message (--force)"}[sendForce])
			fmt.Println("queued:", path)
			return nil
		},
	}

	resumeCmd = &cobra.Command{
		Use:   "resume <session title or ticket id>...",
		Short: "Ask the running cs to resume paused or archived sessions, without a prompt (as r does); at most 3 restore at once",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			log.Initialize(false)
			for _, name := range args {
				path, err := app.QueueResume(name)
				if err != nil {
					return err
				}
				log.InfoLog.Printf("cs resume: queued %s", filepath.Base(path))
				fmt.Println("queued:", path)
			}
			return nil
		},
	}

	archiveCmd = &cobra.Command{
		Use:   "archive <session title or ticket id>...",
		Short: "Ask the running cs to archive sessions, in the terminal or the web UI (as D does): each as soon as it is idle, or now with --force. Waits up to a minute and says what happened",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			log.Initialize(false)
			from := status.KeyFromEnv(os.Getenv)
			if from == "" {
				from = "terminal"
			}
			if archiveCancel {
				for _, name := range args {
					dropped, err := app.CancelArchive(name)
					if err != nil {
						return err
					}
					if dropped {
						log.InfoLog.Printf("cs archive: %s cancelled the request for %s", from, name)
						fmt.Println(name + ": request dropped")
					} else {
						fmt.Println(name + ": no request waiting")
					}
				}
				return nil
			}
			return app.RequestArchive(args, from, archiveForce, os.Stdout)
		},
	}

	resetCmd = &cobra.Command{
		Use:   "reset",
		Short: "Reset all stored instances",
		RunE: func(cmd *cobra.Command, args []string) error {
			log.Initialize(false)
			defer log.Close()

			log.InfoLog.Printf("cs reset: deleting every stored session, tmux session and worktree")
			state := config.LoadState()
			storage, err := session.NewStorage(state)
			if err != nil {
				return fmt.Errorf("failed to initialize storage: %w", err)
			}
			if err := storage.DeleteAllInstances(); err != nil {
				return fmt.Errorf("failed to reset storage: %w", err)
			}
			fmt.Println("Storage has been reset successfully")

			if err := tmux.CleanupSessions(cmd2.MakeExecutor()); err != nil {
				return fmt.Errorf("failed to cleanup tmux sessions: %w", err)
			}
			fmt.Println("Tmux sessions have been cleaned up")

			if err := git.CleanupWorktrees(); err != nil {
				return fmt.Errorf("failed to cleanup worktrees: %w", err)
			}
			fmt.Println("Worktrees have been cleaned up")

			// Kill any daemon that's running.
			if err := daemon.StopDaemon(); err != nil {
				return err
			}
			fmt.Println("daemon has been stopped")

			return nil
		},
	}

	debugCmd = &cobra.Command{
		Use:   "debug",
		Short: "Print debug information like config paths",
		RunE: func(cmd *cobra.Command, args []string) error {
			log.Initialize(false)
			defer log.Close()

			cfg := config.LoadConfig()

			configDir, err := config.GetConfigDir()
			if err != nil {
				return fmt.Errorf("failed to get config directory: %w", err)
			}
			configJson, _ := json.MarshalIndent(cfg, "", "  ")

			fmt.Printf("Config: %s\n%s\n", filepath.Join(configDir, config.ConfigFileName), configJson)

			// With Linear configured, prove the credentials and view id work by
			// listing what the dispatcher would see. Read-only.
			if cfg.Linear.Enabled || linearFlag {
				key := cfg.LinearAPIKey()
				if key == "" {
					fmt.Println("\nLinear: enabled, but no API key (set LINEAR_API_KEY)")
					return nil
				}
				client := linear.NewClient(key)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				issues, err := client.ViewIssues(ctx, cfg.Linear.ViewID)
				if err != nil {
					return fmt.Errorf("linear view check failed: %w", err)
				}
				rule := linear.DoneRule{StateTypes: cfg.Linear.DoneStateTypes, StateIDs: cfg.Linear.DoneStateIDs}
				fmt.Printf("\nLinear view %s: %d issues\n", cfg.Linear.ViewID, len(issues))
				for _, is := range issues {
					doneMark := ""
					if rule.IsDone(is) {
						doneMark = " (done)"
					}
					if is.DueDate != "" {
						doneMark += " (due " + is.DueDate + ")"
					}
					fmt.Printf("  %-10s %-14s %s%s\n", is.Identifier, is.StateName, is.Title, doneMark)
				}
			}

			// What the review watcher would pick up, read-only.
			if reviewsFlag {
				var instances []session.InstanceData
				if err := json.Unmarshal(config.LoadState().GetInstances(), &instances); err != nil {
					return fmt.Errorf("reading sessions: %w", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				return app.PreviewReviews(ctx, cfg, instances)
			}

			return nil
		},
	}

	versionCmd = &cobra.Command{
		Use:   "version",
		Short: "Print the version number",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("%s version %s\n", binName, version)
			fmt.Printf("https://github.com/smtg-ai/claude-squad/releases/tag/v%s\n", version)
		},
	}
)

func init() {
	rootCmd.Flags().StringVarP(&programFlag, "program", "p", "",
		"Program to run in new instances (e.g. 'aider --model ollama_chat/gemma3:1b')")
	rootCmd.Flags().BoolVarP(&autoYesFlag, "autoyes", "y", false,
		"[experimental] If enabled, all instances will automatically accept prompts")
	rootCmd.Flags().BoolVar(&daemonFlag, "daemon", false, "Run a program that loads all sessions"+
		" and runs autoyes mode on them.")
	rootCmd.Flags().BoolVar(&linearFlag, "linear", false,
		"Enable the Linear dispatcher (same as linear.enabled=true in the config)")
	debugCmd.Flags().BoolVar(&linearFlag, "linear", false,
		"Also check the Linear view configured in linear.view_id")

	debugCmd.Flags().BoolVar(&reviewsFlag, "reviews", false,
		"Also list the pull requests review_watch would have reviewed now, and in which session")

	// Hide the daemonFlag as it's only for internal use
	err := rootCmd.Flags().MarkHidden("daemon")
	if err != nil {
		panic(err)
	}

	rootCmd.AddCommand(debugCmd)
	rootCmd.AddCommand(versionCmd)
	rootCmd.AddCommand(resetCmd)
	rootCmd.AddCommand(hookCmd)
	rootCmd.AddCommand(sendCmd)
	rootCmd.AddCommand(resumeCmd)
	rootCmd.AddCommand(archiveCmd)

	sendCmd.Flags().BoolVar(&sendForce, "force", false, "Replace a message already queued for the session")
	sendCmd.Flags().BoolVar(&sendShow, "show", false, "Show the message queued for the session")
	sendCmd.Flags().BoolVar(&sendCancel, "cancel", false, "Drop the message queued for the session")
	archiveCmd.Flags().BoolVar(&archiveForce, "force", false, "Archive even mid-turn (stops Claude) or with unsent text in the input box")
	archiveCmd.Flags().BoolVar(&archiveCancel, "cancel", false, "Drop a request that is still waiting")
	addWatchCommands(rootCmd)
}

var sendForce, sendShow, sendCancel, archiveForce, archiveCancel bool

// sendHasStdin reports whether a message can come from stdin (not a terminal).
func sendHasStdin() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice == 0
}

func main() {
	// Extract the binary name from how this was invoked
	binName = filepath.Base(os.Args[0])
	rootCmd.Use = binName
	// Errors are printed once, below, without the usage text.
	rootCmd.SilenceUsage = true
	rootCmd.SilenceErrors = true

	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}
