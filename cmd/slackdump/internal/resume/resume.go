// Copyright (c) 2021-2026 Rustam Gilyazov and Contributors.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package resume

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jmoiron/sqlx"
	"github.com/rusq/slack"
	"github.com/sosodev/duration"

	"github.com/rusq/slackdump/v4"
	"github.com/rusq/slackdump/v4/cmd/slackdump/internal/archive"
	"github.com/rusq/slackdump/v4/cmd/slackdump/internal/bootstrap"
	"github.com/rusq/slackdump/v4/cmd/slackdump/internal/cfg"
	dedupecmd "github.com/rusq/slackdump/v4/cmd/slackdump/internal/diag/dedupe"
	"github.com/rusq/slackdump/v4/cmd/slackdump/internal/golang/base"
	"github.com/rusq/slackdump/v4/cmd/slackdump/internal/progress"
	"github.com/rusq/slackdump/v4/internal/chunk/backend/dbase"
	"github.com/rusq/slackdump/v4/internal/chunk/control"
	"github.com/rusq/slackdump/v4/internal/client"
	"github.com/rusq/slackdump/v4/internal/structures"
	"github.com/rusq/slackdump/v4/source"
	"github.com/rusq/slackdump/v4/stream"
)

//go:embed assets/resume.md
var mdResume string

var CmdResume = &base.Command{
	UsageLine:   "slackdump resume [flags] <archive or directory> [link1 [link2 ...]]",
	Short:       "resumes archive process from the last checkpoint",
	Long:        mdResume,
	PrintFlags:  true,
	RequireAuth: true,
	FlagMask:    cfg.OmitOutputFlag | cfg.OmitUserCacheFlag | cfg.OmitChunkFileMode | cfg.OmitRecordFilesFlag | cfg.OmitChunkCacheFlag | cfg.OmitYesManFlag,
	Wizard:      archiveWizard,
}

type ResumeParams struct {
	// Refresh the list of channels from the server.  Allows
	// adding non-existing channels that appeared since the last
	// run.
	Refresh bool
	// IncludeThreads includes scanning of the threads in the archive
	// and checking if there are any new messages in them.
	IncludeThreads bool
	// SearchThread discovers thread roots from hits in the requested window
	// instead of polling ordinary stored threads.
	SearchThread bool
	// SearchThreadChangedOnly skips search-discovered threads when their
	// matched messages agree with the archive. It implies SearchThread.
	SearchThreadChangedOnly bool
	// RecordOnlyNewUsers if set to false (default), records only updated or
	// new users. If set to true, records all users from the workspace again,
	// not just changed.
	RecordOnlyNewUsers bool
	// Lookback moves each stored resume timestamp backward to cover activity
	// on recently archived messages.
	Lookback *extDuration
	// SkipCompleteThreads skips threads where the database already holds all
	// replies (DB count == API reply_count + 1).  Faster, but won't detect
	// edited or deleted messages.  Use only when threads are append-only.
	SkipCompleteThreads bool
	// SkipStaleThreads, if set to a non-zero duration, drops thread entities
	// whose latest known reply is older than the duration before they are
	// dispatched.  This is a pre-API filter that avoids fetching the first
	// page of replies for dormant threads.  Default (zero/unset) = disabled.
	SkipStaleThreads *extDuration
	// SkipStaleChannels, if set to a non-zero duration, drops channel
	// entities whose latest known message is older than the duration before
	// they are dispatched.  Pair with a periodic full-sweep run so dormant
	// channels are still revisited for resurrection coverage.  Default
	// (zero/unset) = disabled.
	SkipStaleChannels *extDuration
	// Dedupe runs duplicate entity cleanup after a successful resume.
	Dedupe bool
}

var resumeFlags = ResumeParams{
	Lookback:          (*extDuration)(duration.FromTimeDuration(7 * 24 * time.Hour)),
	SkipStaleThreads:  new(extDuration),
	SkipStaleChannels: new(extDuration),
}

var progressFlags progress.Flags

func init() {
	progressFlags.Bind(&CmdResume.Flag)
	CmdResume.Run = runResume
	CmdResume.Flag.BoolVar(&resumeFlags.Refresh, "refresh", false, "refresh the list of channels")
	CmdResume.Flag.BoolVar(&resumeFlags.IncludeThreads, "threads", false, "include threads (slow, and flaky business)")
	CmdResume.Flag.BoolVar(&resumeFlags.SearchThread, "search-thread", false, "discover ordinary threads with Slack search instead of polling known threads")
	CmdResume.Flag.BoolVar(&resumeFlags.SearchThreadChangedOnly, "search-thread-changed-only", false, "use Slack thread search and fetch threads with new or differing hits")
	CmdResume.Flag.BoolVar(&resumeFlags.RecordOnlyNewUsers, "only-new-users", true, "record only new or updated users")
	CmdResume.Flag.Var(resumeFlags.Lookback, "lookback", "lookback window `duration`")
	CmdResume.Flag.BoolVar(&resumeFlags.SkipCompleteThreads, "skip-complete-threads", false, "skip threads where DB already has all replies (faster, but won't detect edits/deletes)")
	CmdResume.Flag.Var(resumeFlags.SkipStaleThreads, "skip-stale-threads", "skip thread entities whose latest reply is older than this `duration` (default: disabled)")
	CmdResume.Flag.Var(resumeFlags.SkipStaleChannels, "skip-stale-channels", "skip channel entities whose latest message is older than this `duration` (default: disabled; pair with a periodic full-sweep run)")
	CmdResume.Flag.BoolVar(&resumeFlags.Dedupe, "dedupe", false, "run dedupe cleanup after successful resume finish")
}

var runDedupe = func(ctx context.Context, conn *sqlx.DB, opts dedupecmd.Options) (dedupecmd.Result, error) {
	return dedupecmd.Run(ctx, conn, opts)
}

var (
	errRunArchiveController    = errors.New("error running archive controller")
	errFinishArchiveController = errors.New("error finalizing archive controller")
)

type archiveRunner interface {
	RunNoTransform(ctx context.Context, latest *structures.EntityList) error
	Finish() error
}

func runResume(ctx context.Context, cmd *base.Command, args []string) error {
	return runResumeWithClient(ctx, cmd, args, bootstrap.Slack)
}

func runResumeWithClient(ctx context.Context, cmd *base.Command, args []string, newClient func(context.Context, ...client.Option) (client.Slack, error)) error {
	if len(args) < 1 {
		base.SetExitStatus(base.SInvalidParameters)
		return errors.New("expected at least one argument")
	}
	dir := args[0]

	// parse the entity list, if it's present.
	list, err := structures.NewEntityList(args[1:])
	if err != nil {
		base.SetExitStatus(base.SUserError)
		return err
	}

	src, err := source.Load(ctx, dir)
	if err != nil {
		base.SetExitStatus(base.SInvalidParameters)
		return err
	}
	defer src.Close() // ensure the source is closed in case we return early.

	if !src.Type().Has(source.FDatabase) {
		base.SetExitStatus(base.SInvalidParameters)
		return fmt.Errorf("source type %q does not support resume, use 'slackdump convert -f database' to convert it", src.Type())
	}

	lookback := time.Duration((*duration.Duration)(resumeFlags.Lookback).ToTimeDuration())
	channelCutoff := computeCutoff(resumeFlags.SkipStaleChannels)
	var resumeList *structures.EntityList
	var search *searchThreadResume
	if resumeFlags.SearchThread || resumeFlags.SearchThreadChangedOnly {
		search, err = prepareSearchThreadResume(ctx, src, dir, lookback, channelCutoff, list)
		if err != nil || search == nil {
			return err
		}
		resumeList = search.list
	} else {
		threadCutoff := computeCutoff(resumeFlags.SkipStaleThreads)
		result, err := latest(ctx, src, resumeFlags.IncludeThreads, resumeFlags.SkipCompleteThreads, lookback, threadCutoff, channelCutoff, list)
		if err != nil {
			base.SetExitStatus(base.SApplicationError)
			return fmt.Errorf("error loading latest timestamps: %w", err)
		}
		switch decideResume(result) {
		case resumeDecisionInvalidArchive:
			base.SetExitStatus(base.SInvalidParameters)
			return fmt.Errorf("the archive does not contain any data: %s", dir)
		case resumeDecisionNoop:
			cfg.Log.InfoContext(ctx, "all resume entities were skipped by stale filters", "database", dir, "skipped", result.skippedStale)
			return nil
		}
		resumeList = result.list
	}

	client, err := newClient(ctx)
	if err != nil {
		base.SetExitStatus(base.SInitializationError)
		return fmt.Errorf("error creating slackdump session: %w", err)
	}
	info, err := client.AuthTestContext(ctx)
	if err != nil {
		base.SetExitStatus(base.SInitializationError)
		return fmt.Errorf("error getting workspace info: %w", err)
	}

	// ensure the repository is for the same workspace.
	if err := ensureSameWorkspace(ctx, src, info); err != nil {
		base.SetExitStatus(base.SInitializationError)
		return fmt.Errorf("error ensuring the same workspace: %w", err)
	}

	// Discovery must finish before DBController opens a new archive session.
	var searchOpt stream.Option
	if search != nil {
		searchOpt, err = search.discover(ctx, client)
		if err != nil {
			base.SetExitStatus(base.SApplicationError)
			return err
		}
	}
	// closing off the sourcer, as we don't need it anymore.
	if err := src.Close(); err != nil {
		base.SetExitStatus(base.SApplicationError)
		return fmt.Errorf("error closing source: %w", err)
	}

	// connecting to the database in read-write mode.
	wconn, err := bootstrap.Database(dir)
	if err != nil {
		base.SetExitStatus(base.SInitializationError)
		return fmt.Errorf("error opening database: %w", err)
	}
	defer wconn.Close()

	cf := control.Flags{
		Refresh:       resumeFlags.Refresh,
		ChannelUsers:  cfg.OnlyChannelUsers,
		ChannelTypes:  cfg.ChannelTypes,
		IncludeLabels: cfg.IncludeCustomLabels,
		MemberOnly:    cfg.MemberOnly,
	}
	// inclusive is false, because we don't want to include the latest message
	// which is already in the database.
	streamOpts := []stream.Option{
		stream.OptInclusive(false),
		stream.OptIncludeOlderCanvasRoots(),
	}
	// --skip-complete-threads controls completeness checks for both ordinary
	// message threads and canvas discussions.
	if resumeFlags.SkipCompleteThreads {
		streamOpts = append(streamOpts,
			stream.OptSkipThreadFunc(dbase.NewThreadSkipper(wconn)),
			stream.OptSkipCanvasThreadFunc(dbase.NewCanvasThreadSkipper(wconn)),
		)
	}
	if searchOpt != nil {
		streamOpts = append(streamOpts, searchOpt)
	}
	ctrl, err := archive.DBController(
		ctx,
		cmd.Name(),
		wconn,
		client,
		dir,
		cf,
		streamOpts,
		archive.WithFileDeduplication(),
		archive.WithDatabaseOptions(
			dbase.WithOnlyNewOrChangedUsers(resumeFlags.RecordOnlyNewUsers),
		),
	)
	if err != nil {
		base.SetExitStatus(base.SInitializationError)
		return fmt.Errorf("error creating archive controller: %w", err)
	}
	defer func() {
		if closeErr := ctrl.Close(); closeErr != nil {
			slog.ErrorContext(ctx, "unable to close archive controller", "error", closeErr)
		}
	}()

	if err := runArchiveAndCleanup(ctx, ctrl, resumeList, wconn, dir, resumeFlags.Dedupe); err != nil {
		if errors.Is(err, errRunArchiveController) {
			base.SetExitStatus(base.SApplicationError)
		}
		if errors.Is(err, errFinishArchiveController) {
			base.SetExitStatus(base.SApplicationError)
		}
		return err
	}

	return nil
}

type resumeDecision int

const (
	resumeDecisionContinue resumeDecision = iota
	resumeDecisionInvalidArchive
	resumeDecisionNoop
)

func decideResume(r latestResult) resumeDecision {
	if r.list != nil && !r.list.IsEmpty() {
		return resumeDecisionContinue
	}
	if !r.hasSourceData {
		return resumeDecisionInvalidArchive
	}
	if r.skippedStale > 0 {
		return resumeDecisionNoop
	}
	return resumeDecisionInvalidArchive
}

func runArchiveAndCleanup(ctx context.Context, runner archiveRunner, latest *structures.EntityList, conn *sqlx.DB, dir string, dedupeEnabled bool) error {
	if err := runner.RunNoTransform(ctx, latest); err != nil {
		return fmt.Errorf("%w: %w", errRunArchiveController, err)
	}
	if err := runner.Finish(); err != nil {
		return fmt.Errorf("%w: %w", errFinishArchiveController, err)
	}
	if err := runDedupeAfterFinish(ctx, conn, dir, dedupeEnabled); err != nil {
		slog.WarnContext(ctx, "post-finish dedupe failed; resume run is complete", "database", dir, "error", err)
	}
	return nil
}

func runDedupeAfterFinish(ctx context.Context, conn *sqlx.DB, dir string, enabled bool) error {
	if !enabled {
		return nil
	}
	_, err := runDedupe(ctx, conn, dedupecmd.Options{
		Execute:  true,
		Database: dir,
	})
	return err
}

type latestResult struct {
	list          *structures.EntityList
	hasSourceData bool
	skippedStale  int
}

func latest(ctx context.Context, src source.Resumer, includeThreads bool, skipCompleteThreads bool, lookBack time.Duration, threadCutoff, channelCutoff *time.Time, other *structures.EntityList) (latestResult, error) {
	if lookBack > 0 {
		lookBack = -lookBack
	}
	latest, err := src.Latest(ctx)
	if err != nil {
		return latestResult{}, fmt.Errorf("error loading latest timestamps: %w", err)
	}
	result := latestResult{
		list:          &structures.EntityList{},
		hasSourceData: len(latest) > 0,
	}
	if len(latest) == 0 && (other == nil || other.IsEmpty()) {
		return result, nil
	}

	if cfg.Verbose {
		strlatest(latest)
	}

	ei := make([]structures.EntityItem, 0, len(latest))
	for sl, ts := range latest {
		if sl.IsThread() && !includeThreads {
			continue
		}
		if sl.IsThread() && threadCutoff != nil && ts.Before(*threadCutoff) {
			result.skippedStale++
			continue
		}
		if !sl.IsThread() && channelCutoff != nil && ts.Before(*channelCutoff) {
			result.skippedStale++
			continue
		}
		item := structures.EntityItem{
			Id:      sl.String(),
			Oldest:  ts.Add(lookBack),
			Latest:  time.Time(cfg.Latest),
			Include: true,
		}
		ei = append(ei, item)
		debugprint(fmt.Sprintf("%s: %d->%d", item.Id, ts.UTC().UnixMicro(), item.Oldest.UnixMicro()))
	}
	el := structures.NewEntityListFromItems(ei...)
	el.Overlay(other)
	result.list = el

	return result, nil
}

func debugprint(a ...any) {
	if cfg.Verbose {
		fmt.Println(a...)
	}
}

func strlatest(l map[structures.SlackLink]time.Time) string {
	var buf strings.Builder
	tw := tabwriter.NewWriter(&buf, 0, 0, 1, ' ', 0)
	fmt.Fprintln(tw, "Group ID\tLatest")
	for gid, ts := range l {
		fmt.Fprintf(tw, "%s\t%s\n", gid, ts.Format("2006-01-02 15:04:05 MST"))
	}
	if err := tw.Flush(); err != nil {
		slog.Error("flushing went wrong", "error", err)
	}
	return buf.String()
}

func ensureSameWorkspace(ctx context.Context, src source.Sourcer, info *slackdump.WorkspaceInfo) error {
	lg := cfg.Log.With("in", "ensureSameWorkspace")
	var srcTeamID string
	wsp, err := src.WorkspaceInfo(ctx)
	if err != nil {
		if !errors.Is(err, source.ErrNotFound) {
			return fmt.Errorf("error getting workspace info: %w", err)
		}

		lg.DebugContext(ctx, "workspace info not found, trying to get team ID from users")
		srcTeamID, err = usersTeam(ctx, src)
		if err != nil {

			lg.DebugContext(ctx, "team ID not found in users, trying to get team ID from channels")
			srcTeamID, err = channelsTeam(ctx, src)
			if err != nil {
				lg.DebugContext(ctx, `¯\_(ツ)_/¯`)
				return source.ErrNotFound
			}
		}
	} else {
		srcTeamID = wsp.TeamID
	}

	if srcTeamID != info.TeamID {
		return fmt.Errorf("database workspace %s does not match session workspace %s", srcTeamID, info.TeamID)
	}
	return nil
}

// usersTeam returns the team ID of the team with the most users.
func usersTeam(ctx context.Context, src source.Sourcer) (string, error) {
	users, err := src.Users(ctx)
	if err != nil {
		return "", fmt.Errorf("error getting users: %w", err)
	}
	if len(users) == 0 {
		return "", errors.New("no users found")
	}

	// count users per team
	teams := make(map[string]int, 1)
	for _, u := range users {
		teams[u.TeamID]++
	}

	// find the team with most users
	var (
		maxUsers int
		teamID   string
	)
	for t, c := range teams {
		if c > maxUsers {
			maxUsers = c
			teamID = t
		}
	}
	if maxUsers == 0 {
		return "", source.ErrNotFound
	}

	// check if there are more than one team with max users
	maxCount := 0
	for _, v := range teams {
		if v == maxUsers {
			maxCount++
		}
	}
	if maxCount > 1 {
		return "", errors.New("ambiguous team count")
	}

	return teamID, nil
}

// channelsTeam returns the team ID of the first public channel with a
// shared team ID.
func channelsTeam(ctx context.Context, src source.Sourcer) (string, error) {
	channels, err := src.Channels(ctx)
	if err != nil {
		return "", fmt.Errorf("error getting channels: %w", err)
	}
	if len(channels) == 0 {
		return "", errors.New("no channels found")
	}
	for _, c := range channels {
		if !c.IsGroup && !c.IsIM && !c.IsMpIM && len(c.SharedTeamIDs) > 0 && c.SharedTeamIDs[0] != "" {
			return c.SharedTeamIDs[0], nil
		}
	}
	return "", source.ErrNotFound
}

// computeCutoff returns the absolute time before which entities are
// considered stale.  Returns nil when d is nil or represents a zero/
// negative duration, in which case callers should treat the filter as
// disabled.
func computeCutoff(d *extDuration) *time.Time {
	if d == nil {
		return nil
	}
	dur := time.Duration((*duration.Duration)(d).ToTimeDuration())
	if dur <= 0 {
		return nil
	}
	t := time.Now().Add(-dur)
	return &t
}

type extDuration duration.Duration

func (d *extDuration) Set(s string) error {
	// match ISO 8601 duration format
	s = strings.ToUpper(s)
	if !strings.HasPrefix(s, "P") {
		s = "P" + s
	}
	dur, err := duration.Parse(s)
	if err != nil {
		return err
	}
	*d = extDuration(*dur)
	return nil
}

func (d *extDuration) String() string {
	return strings.ToLower((*duration.Duration)(d).String())
}

func (d *extDuration) IsBoolFlag() bool {
	return false
}

type searchThreadResume struct {
	list     *structures.EntityList
	channels map[string]struct{}
	window   searchThreadWindow
	baseline searchThreadBaseline
}

// prepareSearchThreadResume returns a nil plan when there is nothing to resume.
func prepareSearchThreadResume(ctx context.Context, src source.Sourcer, dir string, lookback time.Duration, cutoff *time.Time, explicit *structures.EntityList) (*searchThreadResume, error) {
	historySource, ok := src.(interface {
		ResumeChannelHistory(context.Context) (map[string]time.Time, error)
	})
	if !ok {
		base.SetExitStatus(base.SApplicationError)
		return nil, errors.New("archive does not support channel history resume")
	}
	history, err := historySource.ResumeChannelHistory(ctx)
	if err != nil {
		base.SetExitStatus(base.SApplicationError)
		return nil, fmt.Errorf("error loading latest timestamps: %w", err)
	}
	result, channels, inferredStart := searchThreadChannels(history, lookback, cutoff, explicit)
	switch decideSearchResume(result, resumeFlags.Refresh) {
	case resumeDecisionInvalidArchive:
		base.SetExitStatus(base.SInvalidParameters)
		return nil, fmt.Errorf("archive %s has no ordinary channel history; specify a channel or a thread to resume", dir)
	case resumeDecisionNoop:
		cfg.Log.InfoContext(ctx, "no channels or explicit threads to resume", "database", dir, "skipped_stale", result.skippedStale)
		return nil, nil
	}

	search := &searchThreadResume{list: result.list, channels: channels}
	if len(channels) == 0 {
		return search, nil
	}
	start := structures.NVLTime(time.Time(cfg.Oldest), inferredStart)
	search.window, err = newSearchThreadWindow(start, time.Time(cfg.Latest))
	if err != nil {
		base.SetExitStatus(base.SInvalidParameters)
		return nil, err
	}
	if resumeFlags.SearchThreadChangedOnly {
		search.baseline, ok = src.(searchThreadBaseline)
		if !ok {
			base.SetExitStatus(base.SApplicationError)
			return nil, errors.New("archive does not support thread message comparison")
		}
	}
	return search, nil
}

func (search *searchThreadResume) discover(ctx context.Context, cl client.Slack) (stream.Option, error) {
	if len(search.channels) == 0 {
		return nil, ctx.Err()
	}
	return search.window.addThreads(ctx, stream.New(cl, cfg.Limits), search.list, search.channels, search.baseline)
}

// Live Slack search trials, 2026-11-19.
//
// We searched the same 90 days in three workspaces, once as a full
// window and again in seven-day slices, with six days in the last slice.
// The combined slices returned the same messages as the full search.
//
// We counted each archived thread once if its parent or a reply was
// posted during the window. The older parents were posted before the
// window and discovered through replies posted within it.
//
// Reply counts cover archived replies still present in Slack.
//
//   Workspace A found all 172 threads, including 13 with older parents.
//   Search matched all 680 of 680 archived replies.
//
//   Workspace B found all 114 threads, including 4 with older parents.
//   Search matched all 653 archived replies.
//
//   Workspace C found all 501 threads, including 38 with older parents.
//   Search matched all 2,410 archived replies.
//
// A separate direct fetch retrieved all 13 older parents in workspace A.

type searchThreadWindow struct {
	from, to time.Time
}

func newSearchThreadWindow(from, to time.Time) (searchThreadWindow, error) {
	if from.IsZero() {
		return searchThreadWindow{}, errors.New("cannot infer a search start from the selected channels; specify -time-from")
	}
	if !from.Before(to) {
		return searchThreadWindow{}, errors.New("-search-thread start must be earlier than -time-to")
	}
	// Slack timestamps have microsecond precision. Rounding an exclusive
	// bound upward preserves all Slack timestamps before the requested end.
	end := to.UTC().Truncate(time.Microsecond)
	if end.Before(to) {
		end = end.Add(time.Microsecond)
	}
	return searchThreadWindow{from: from.UTC(), to: end}, nil
}

func searchThreadChannels(history map[string]time.Time, lookback time.Duration, cutoff *time.Time, explicit *structures.EntityList) (latestResult, map[string]struct{}, time.Time) {
	if lookback > 0 {
		lookback = -lookback
	}
	result := latestResult{hasSourceData: len(history) > 0}
	items := make([]structures.EntityItem, 0, len(history))
	for channelID, timestamp := range history {
		var oldest time.Time
		if !timestamp.IsZero() {
			if cutoff != nil && timestamp.Before(*cutoff) {
				result.skippedStale++
				continue
			}
			oldest = timestamp.Add(lookback)
		}
		items = append(items, structures.EntityItem{
			Id: channelID, Include: true, Oldest: oldest, Latest: time.Time(cfg.Latest),
		})
	}
	result.list = structures.NewEntityListFromItems(items...)
	result.list.Overlay(explicit)

	channels := make(map[string]struct{})
	var earliest time.Time
	for _, item := range result.list.Index() {
		if !item.Include || strings.Contains(item.Id, structures.LinkSep) {
			continue
		}
		channels[item.Id] = struct{}{}
		if !item.Oldest.IsZero() && (earliest.IsZero() || item.Oldest.Before(earliest)) {
			earliest = item.Oldest
		}
	}
	return result, channels, earliest
}

func decideSearchResume(result latestResult, refresh bool) resumeDecision {
	if result.list.HasIncludes() {
		return resumeDecisionContinue
	}
	if !result.hasSourceData && !result.list.HasExcludes() {
		return resumeDecisionInvalidArchive
	}
	if refresh {
		return resumeDecisionContinue
	}
	return resumeDecisionNoop
}

type searchThreadBaseline interface {
	ResumeThreadMessage(ctx context.Context, channelID string, parentID, messageID int64) (*slack.Message, error)
}

func (w searchThreadWindow) addThreads(ctx context.Context, s *stream.Stream, list *structures.EntityList, channels map[string]struct{}, baseline searchThreadBaseline) (stream.Option, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	roots := make(map[structures.SlackLink][]stream.SearchThreadHit)
	if len(channels) == 0 {
		return stream.OptSearchThreadResumeWithHits(channels, roots), nil
	}

	// Remember explicit roots and exclusions, including timestamp spellings
	// accepted by the direct-link parser that omit trailing fractional zeros.
	explicit := make(map[string]struct{})
	for id := range list.Index() {
		channel, ts, ok := strings.Cut(id, structures.LinkSep)
		if !ok {
			continue
		}
		if _, fraction, ok := strings.Cut(ts, "."); ok && len(fraction) < 6 {
			ts += strings.Repeat("0", 6-len(fraction))
		}
		explicit[channel+structures.LinkSep+ts] = struct{}{}
	}

	type discoveredThread struct {
		parentTime time.Time
		hits       []stream.SearchThreadHit
	}
	var items []structures.EntityItem
	skippedMalformed := 0
	const (
		day              = 24 * time.Hour
		searchMatchLimit = 10_000
		searchPageLimit  = 100
	)
	errSearchLimit := errors.New("search result limit reached")
	var search func(from, to time.Time) error
	search = func(from, to time.Time) error {
		firstDay, endDay := from.UTC().Truncate(day), to.UTC().Truncate(day)
		if endDay.Before(to) {
			endDay = endDay.AddDate(0, 0, 1)
		}
		query := fmt.Sprintf("is:thread after:%s before:%s",
			firstDay.AddDate(0, 0, -2).Format(time.DateOnly),
			endDay.AddDate(0, 0, 2).Format(time.DateOnly))
		pages, rawMatches, total, reportedPages := 0, 0, 0, 0
		cursors := map[string]struct{}{"*": {}}
		pending := make(map[structures.SlackLink]discoveredThread)
		malformed := 0
		err := s.SearchMessagePages(ctx, query, func(cursor string, page *slack.SearchMessages) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			pages++
			rawMatches += len(page.Matches)
			if pages == 1 {
				total = max(page.Total, page.Paging.Total, page.Pagination.TotalCount)
				reportedPages = max(page.Paging.Pages, page.Pagination.PageCount)
			}
			cfg.Log.DebugContext(ctx, "thread search page",
				"from", from, "to", to, "cursor", cursor, "next_cursor", page.NextCursor,
				"total", total, "matches", len(page.Matches), "raw_matches", rawMatches)
			if page.NextCursor != "" {
				if _, seen := cursors[page.NextCursor]; seen {
					return errors.New("repeated search cursor")
				}
				cursors[page.NextCursor] = struct{}{}
			}
			if pages == 1 && (total >= searchMatchLimit || reportedPages >= searchPageLimit) {
				return errSearchLimit
			}
			// The trials did not show clipping with understated first-page counts.
			// Stop at page 100 in case Slack does clip results in that situation.
			if pages == searchPageLimit {
				return errSearchLimit
			}
			for _, hit := range page.Matches {
				if _, ok := channels[hit.Channel.ID]; !ok {
					continue
				}
				hitTS, err := structures.ParseCanonicalSlackTS(hit.Timestamp)
				if err != nil {
					malformed++
					continue
				}
				if hitTS.Before(from) || !hitTS.Before(to) {
					continue
				}
				root, parentTS, ok := parseSearchThreadRoot(hit, hitTS)
				if !ok {
					malformed++
					continue
				}
				if _, exists := explicit[root.String()]; exists {
					continue
				}
				_, knownRoot := roots[root]
				discovered, pendingRoot := pending[root]
				if baseline != nil && !knownRoot && !pendingRoot {
					archived, err := baseline.ResumeThreadMessage(ctx, root.Channel, parentTS.UnixMicro(), hitTS.UnixMicro())
					if err != nil {
						return fmt.Errorf("look up archived thread %s message %s: %w", root, hit.Timestamp, err)
					}
					if archived != nil && equalSearchThreadContent(hit, archived) {
						continue
					}
				}
				discovered.parentTime = parentTS
				discovered.hits = append(discovered.hits, stream.SearchThreadHit{
					Time: hitTS, Permalink: hit.Permalink, Text: hit.Text,
					UserID: hit.User, Username: hit.Username,
				})
				pending[root] = discovered
			}
			if page.NextCursor == "" && rawMatches < total {
				// The reason is unclear. Slack might still count a deleted message in its search cache.
				cfg.Log.WarnContext(ctx, fmt.Sprintf(
					"Slack search returned fewer matches than reported (%d out of %d results missing). Missing hits can belong to threads already identified.",
					total-rawMatches, total), "from", from, "to", to, "total", total, "raw_matches", rawMatches)
			}
			return nil
		})
		if errors.Is(err, errSearchLimit) {
			// Splitting the covered days at an interior midnight narrows both date queries.
			days := (endDay.Unix() - firstDay.Unix()) / int64(day/time.Second)
			mid := firstDay.AddDate(0, 0, int(days/2))
			if !from.Before(mid) || !mid.Before(to) {
				return fmt.Errorf("thread search [%s, %s): %w after %d pages and %d matches (%d matches and %d pages reported); no interior UTC midnight",
					from.Format(time.RFC3339Nano), to.Format(time.RFC3339Nano), err, pages, rawMatches, total, reportedPages)
			}
			cfg.Log.InfoContext(ctx, "splitting thread search window", "from", from, "to", to, "split", mid,
				"pages", pages, "reported_pages", reportedPages, "total", total, "raw_matches", rawMatches)
			if err := search(from, mid); err != nil {
				return err
			}
			return search(mid, to)
		}
		if err != nil {
			return fmt.Errorf("thread search [%s, %s): %w", from.Format(time.RFC3339Nano), to.Format(time.RFC3339Nano), err)
		}
		newRoots := 0
		for root, discovered := range pending {
			if _, exists := roots[root]; !exists {
				newRoots++
				items = append(items, structures.EntityItem{
					Id: root.String(), Include: true,
					Oldest: discovered.parentTime.Add(-time.Microsecond), Latest: w.to,
				})
			}
			roots[root] = append(roots[root], discovered.hits...)
		}
		skippedMalformed += malformed
		cfg.Log.InfoContext(ctx, "thread search window complete", "from", from, "to", to,
			"pages", pages, "total", total, "raw_matches", rawMatches, "new_roots", newRoots)
		return nil
	}
	if err := search(w.from, w.to); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg.Log.InfoContext(ctx, "thread search discovery complete", "channels", len(channels),
		"roots", len(roots), "skipped_malformed", skippedMalformed)

	list.Overlay(structures.NewEntityListFromItems(items...))
	return stream.OptSearchThreadResumeWithHits(channels, roots), nil
}

var slackThreadContentOptions = cmp.Options{
	// The SDK keeps opaque block JSON in private fields.
	cmp.Exporter(func(t reflect.Type) bool {
		return t.PkgPath() == reflect.TypeFor[slack.Blocks]().PkgPath()
	}),
	cmp.Comparer(equalOpaqueJSON),
	cmp.FilterPath(isOpaqueRichTextField, cmp.Comparer(func(a, b string) bool {
		return equalOpaqueJSON(json.RawMessage(a), json.RawMessage(b))
	})),
}

func equalSearchThreadContent(hit slack.SearchMessage, archived *slack.Message) bool {
	// EqualFunc handles nil and empty top-level lists alike. Compare the
	// decoded elements directly so that distinction survives inside them.
	return hit.Text == archived.Text &&
		slices.EqualFunc(hit.Blocks.BlockSet, archived.Blocks.BlockSet, func(a, b slack.Block) bool {
			return cmp.Equal(a, b, slackThreadContentOptions)
		}) &&
		slices.EqualFunc(hit.Attachments, archived.Attachments, func(a, b slack.Attachment) bool {
			return cmp.Equal(a, b, slackThreadContentOptions)
		})
}

func isOpaqueRichTextField(path cmp.Path) bool {
	field, ok := path.Last().(cmp.StructField)
	if !ok || field.Name() != "Raw" {
		return false
	}
	switch path.Index(-2).Type() {
	case reflect.TypeFor[slack.RichTextUnknown](), reflect.TypeFor[slack.RichTextSectionUnknownElement]():
		return true
	}
	return false
}

func equalOpaqueJSON(a, b json.RawMessage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if bytes.Equal(a, b) {
		return true
	}
	left, err := decodeOpaqueJSON(a)
	if err != nil {
		return false
	}
	right, err := decodeOpaqueJSON(b)
	return err == nil && reflect.DeepEqual(left, right)
}

func decodeOpaqueJSON(data json.RawMessage) (any, error) {
	// Object key order is immaterial. Keep numeric values at full precision.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var content any
	err := decoder.Decode(&content)
	return content, err
}

// parseSearchThreadRoot identifies the root from thread_ts. The permalink
// path names the matched message itself, which may be a reply.
func parseSearchThreadRoot(hit slack.SearchMessage, hitTS time.Time) (structures.SlackLink, time.Time, bool) {
	link, err := url.Parse(hit.Permalink)
	if err != nil || link.Scheme != "https" || link.Host == "" {
		return structures.SlackLink{}, time.Time{}, false
	}
	path := strings.Split(strings.TrimPrefix(link.Path, "/"), "/")
	if len(path) != 3 || path[0] != "archives" || path[1] != hit.Channel.ID ||
		path[2] != "p"+strings.Replace(hit.Timestamp, ".", "", 1) {
		return structures.SlackLink{}, time.Time{}, false
	}
	query, err := url.ParseQuery(link.RawQuery)
	if err != nil || len(query["thread_ts"]) != 1 {
		return structures.SlackLink{}, time.Time{}, false
	}
	if cid := query["cid"]; len(cid) > 0 && (len(cid) != 1 || cid[0] != hit.Channel.ID) {
		return structures.SlackLink{}, time.Time{}, false
	}
	root := structures.SlackLink{Channel: hit.Channel.ID, ThreadTS: query.Get("thread_ts")}
	parentTS, err := structures.ParseCanonicalSlackTS(root.ThreadTS)
	if err != nil || parentTS.UnixMicro() <= 0 || parentTS.After(hitTS) {
		return structures.SlackLink{}, time.Time{}, false
	}
	if _, err := structures.ParseLink(root.String()); err != nil {
		return structures.SlackLink{}, time.Time{}, false
	}
	return root, parentTS, true
}
