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

package dbase

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/rusq/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/rusq/slackdump/v4/internal/fixtures"

	"github.com/rusq/slackdump/v4/internal/chunk"
	"github.com/rusq/slackdump/v4/internal/chunk/backend/dbase/repository"
	"github.com/rusq/slackdump/v4/internal/chunk/mock_chunk"
	"github.com/rusq/slackdump/v4/internal/structures"
	"github.com/rusq/slackdump/v4/internal/testutil"
)

func TestOpen(t *testing.T) {
	dir := t.TempDir()
	type args struct {
		ctx  context.Context
		path string
	}
	tests := []struct {
		name    string
		args    args
		checkFn utilityFunc
		fn      any
		wantErr bool
	}{
		{
			name: "opens and migrates the database",
			args: args{
				ctx:  t.Context(),
				path: filepath.Join(dir, t.Name()+".db"),
			},
			checkFn: checkGooseTable,
			wantErr: false,
		},
		{
			name: "rejects directory",
			args: args{
				ctx:  context.Background(),
				path: t.TempDir(),
			},
			wantErr: true,
		},
		{
			name: "rejects directory with OpenRW",
			args: args{
				ctx:  context.Background(),
				path: t.TempDir(),
			},
			wantErr: true,
			fn:      OpenRW,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *Source
			var err error
			if tt.fn != nil {
				switch fn := tt.fn.(type) {
				case func(context.Context, string) (*Source, error):
					got, err = fn(tt.args.ctx, tt.args.path)
				case func(context.Context, string) (*RWSource, error):
					rw, err2 := fn(tt.args.ctx, tt.args.path)
					if err2 == nil {
						rw.Close()
					}
					err = err2
				default:
					t.Fatalf("unsupported fn type %T", tt.fn)
				}
			} else {
				got, err = Open(tt.args.ctx, tt.args.path)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("Open() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != nil {
				defer got.Close()
			}
			if tt.checkFn != nil {
				tt.checkFn(t, testutil.TestDBDSN(t, tt.args.path))
			}
		})
	}
}

func TestOpenRW(t *testing.T) {
	ctx := context.Background()
	t.Run("enables foreign keys on every pooled connection", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "slackdump.sqlite")
		src, err := OpenRW(ctx, path)
		require.NoError(t, err)
		t.Cleanup(func() { src.Close() })

		const n = 3
		src.conn.SetMaxOpenConns(n)
		for i := range n {
			c, err := src.conn.Connx(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { c.Close() })
			var fk int
			require.NoError(t, c.QueryRowxContext(ctx, "PRAGMA foreign_keys").Scan(&fk))
			assert.Equal(t, 1, fk, "foreign_keys on connection %d", i)
		}
	})
}

func Test_validateDBPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-denied stat behavior differs on windows")
	}

	dir := t.TempDir()

	regularFile := filepath.Join(dir, "regular.db")
	require.NoError(t, os.WriteFile(regularFile, nil, 0644))

	dbDir := t.TempDir()
	dbFile := filepath.Join(dbDir, "slackdump.sqlite")
	require.NoError(t, os.WriteFile(dbFile, nil, 0644))

	emptyDir := t.TempDir()

	// Create a symlink to a regular file
	symlinkFile := filepath.Join(dir, "symlink.db")
	require.NoError(t, os.Symlink(regularFile, symlinkFile))

	// Create a symlink to a directory
	symlinkDir := filepath.Join(dir, "symlink_dir")
	require.NoError(t, os.Symlink(dbDir, symlinkDir))

	lockedDir := filepath.Join(dir, "locked")
	require.NoError(t, os.Mkdir(lockedDir, 0755))
	permissionDeniedPath := filepath.Join(lockedDir, "db.sqlite")
	require.NoError(t, os.Chmod(lockedDir, 0000))
	t.Cleanup(func() {
		require.NoError(t, os.Chmod(lockedDir, 0755))
	})
	_, permissionProbeErr := os.Stat(permissionDeniedPath)
	permissionDeniedSupported := errors.Is(permissionProbeErr, os.ErrPermission)

	tests := []struct {
		name       string
		path       string
		wantErr    bool
		wantErrIs  error
		errContain string
	}{
		{
			name:    "non-existent path is allowed",
			path:    filepath.Join(dir, "nonexistent.db"),
			wantErr: false,
		},
		{
			name:       "directory without slackdump.sqlite",
			path:       emptyDir,
			wantErr:    true,
			wantErrIs:  ErrIsDirectory,
			errContain: "no slackdump.sqlite found inside",
		},
		{
			name:       "directory with slackdump.sqlite suggests correct path",
			path:       dbDir,
			wantErr:    true,
			wantErrIs:  ErrIsDirectory,
			errContain: "did you mean",
		},
		{
			name:    "regular file is allowed",
			path:    regularFile,
			wantErr: false,
		},
		{
			name:    "symlink to file is allowed (logs warning)",
			path:    symlinkFile,
			wantErr: false,
		},
		{
			name:       "symlink to directory follows target and rejects",
			path:       symlinkDir,
			wantErr:    true,
			wantErrIs:  ErrIsDirectory,
			errContain: "did you mean",
		},
		{
			name:       "permission denied while stating path is returned",
			path:       permissionDeniedPath,
			wantErr:    true,
			wantErrIs:  os.ErrPermission,
			errContain: "stat:",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantErrIs == os.ErrPermission && !permissionDeniedSupported {
				t.Skipf("skipping permission-denied case: os.Stat(%q) returned %v", permissionDeniedPath, permissionProbeErr)
			}
			err := validateDBPath(tt.path)
			if tt.wantErr {
				require.Error(t, err)
				require.ErrorIs(t, err, tt.wantErrIs)
				if tt.errContain != "" {
					require.Contains(t, err.Error(), tt.errContain)
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestSource_Close(t *testing.T) {
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	tests := []struct {
		name    string
		fields  fields
		wantErr bool
	}{
		{
			name: "closes the connection",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			wantErr: false,
		},
		{
			name: "does not close the connection",
			fields: fields{
				conn:     testDB(t),
				canClose: false,
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			t.Cleanup(func() {
				if err := s.conn.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := s.Close(); (err != nil) != tt.wantErr {
				t.Errorf("Source.Close() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSource_Channels(t *testing.T) {
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx context.Context
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    []slack.Channel
		wantErr bool
	}{
		{
			name: "returns channels",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx: t.Context(),
			},
			prepFn: func(t *testing.T, conn repository.PrepareExtContext) {
				t.Helper()
				ctx := t.Context()
				dbp, err := New(ctx, conn.(*sqlx.DB), SessionInfo{})
				if err != nil {
					t.Fatal(err)
				}
				channels := fixtures.Load[[]slack.Channel](fixtures.TestChannelsJSON)
				for _, ch := range channels {
					if err := dbp.Encode(ctx, &chunk.Chunk{Type: chunk.CChannelInfo, Channel: &ch}); err != nil {
						t.Error(err)
					}
					if len(ch.Members) > 0 {
						if err := dbp.Encode(ctx, &chunk.Chunk{Type: chunk.CChannelUsers, ChannelID: ch.ID, ChannelUsers: ch.Members}); err != nil {
							t.Error(err)
						}
					}
				}
			},
			want:    fixtures.Load[[]slack.Channel](fixtures.TestChannelsJSON),
			wantErr: false,
		},
		{
			name: "should return chunk.Channel if no ChannelInfo chunks are present",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx: t.Context(),
			},
			prepFn: func(t *testing.T, conn repository.PrepareExtContext) {
				t.Helper()
				ctx := t.Context()
				dbp, err := New(ctx, conn.(*sqlx.DB), SessionInfo{})
				if err != nil {
					t.Fatal(err)
				}
				channels := fixtures.Load[[]slack.Channel](fixtures.TestChannelsJSON)
				if err := dbp.Encode(ctx, &chunk.Chunk{Type: chunk.CChannels, Channels: channels}); err != nil {
					t.Error(err)
				}
			},
			want:    fixtures.Load[[]slack.Channel](fixtures.TestChannelsJSON),
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.Channels(tt.args.ctx)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.Channels() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			// channels are sorted by name
			sort.Slice(tt.want, func(i, j int) bool {
				return tt.want[i].Name < tt.want[j].Name
			})
			// Channels() always populates Members (nil → []string{})
			for i := range tt.want {
				if tt.want[i].Members == nil {
					tt.want[i].Members = []string{}
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func checkGooseTable(t *testing.T, conn repository.PrepareExtContext) {
	t.Helper()
	var n int
	if err := conn.QueryRowxContext(t.Context(), "SELECT COUNT(*) FROM goose_db_version").Scan(&n); err != nil {
		t.Error(err)
	}
	if n == 0 {
		t.Error("database not migrated")
	}
}

func Test_migrate(t *testing.T) {
	dir := t.TempDir()
	type args struct {
		ctx  context.Context
		path string
	}
	tests := []struct {
		name    string
		args    args
		wantErr bool
		checkFn utilityFunc
	}{
		{
			name: "migrates the database",
			args: args{
				ctx:  t.Context(),
				path: filepath.Join(dir, t.Name()+".db"),
			},
			wantErr: false,
			checkFn: checkGooseTable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := migrate(tt.args.ctx, tt.args.path); (err != nil) != tt.wantErr {
				t.Errorf("migrate() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.checkFn != nil {
				tt.checkFn(t, testutil.TestDBDSN(t, tt.args.path))
			}
		})
	}
}

func prepTestChunk(c ...*chunk.Chunk) utilityFunc {
	return func(t *testing.T, conn repository.PrepareExtContext) {
		t.Helper()
		ctx := t.Context()
		dbp, err := New(ctx, conn.(*sqlx.DB), SessionInfo{})
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range c {
			if err := dbp.Encode(ctx, ch); err != nil {
				t.Error(err)
			}
		}
	}
}

func TestSource_channelUsers(t *testing.T) {
	testUsers := []string{"U01", "U02", "U03"}
	prepTestChannelUsers := func(ch string) func(t *testing.T, conn repository.PrepareExtContext) {
		return prepTestChunk(&chunk.Chunk{Type: chunk.CChannelUsers, ChannelID: ch, ChannelUsers: testUsers})
	}
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx       context.Context
		channelID string
		prealloc  int
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    []string
		wantErr bool
	}{
		{
			name: "returns channel users",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx:       t.Context(),
				channelID: "C01",
				prealloc:  10,
			},
			prepFn: prepTestChannelUsers("C01"),
			want:   testUsers,
		},
		{
			name: "returns empty slice if no users",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx:       t.Context(),
				channelID: "C02",
				prealloc:  10,
			},
			prepFn: prepTestChannelUsers("C01"),
			want:   []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.channelUsers(tt.args.ctx, tt.args.channelID, tt.args.prealloc)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.channelUsers() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Source.channelUsers() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSource_Users(t *testing.T) {
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx context.Context
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    []slack.User
		wantErr bool
	}{
		{
			name: "returns users",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx: t.Context(),
			},
			prepFn: prepTestChunk(&chunk.Chunk{Type: chunk.CUsers, Users: fixtures.Load[[]slack.User](fixtures.UsersJSON)}),
			want:   testutil.RoundTripJSON(t, fixtures.Load[[]slack.User](fixtures.UsersJSON)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.Users(tt.args.ctx)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.Users() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			sort.Slice(tt.want, func(i, j int) bool { // users are sorted by ID.
				return tt.want[i].ID < tt.want[j].ID
			})
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSource_AllMessages(t *testing.T) {
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx       context.Context
		channelID string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    []testutil.TestResult[slack.Message]
		wantErr bool
	}{
		{
			name: "returns messages",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx:       t.Context(),
				channelID: "C01",
			},
			prepFn: prepTestChunk(&chunk.Chunk{Type: chunk.CMessages, ChannelID: "C01", Messages: fixtures.Load[[]slack.Message](fixtures.TestChannelEveryoneMessagesNativeExport)}),
			want:   testutil.SliceToTestResult(fixtures.Load[[]slack.Message](fixtures.TestChannelEveryoneMessagesNativeExport)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.AllMessages(tt.args.ctx, tt.args.channelID)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.AllMessages() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			sort.Slice(tt.want, func(i, j int) bool { // messages are sorted by timestamp.
				return tt.want[i].V.Timestamp < tt.want[j].V.Timestamp
			})
			testutil.AssertIterResult(t, tt.want, got)
		})
	}
}

func TestSource_AllThreadMessages(t *testing.T) {
	threadMsg := []slack.Message{
		{Msg: slack.Msg{Timestamp: "1234567890.000001", ThreadTimestamp: "1234567890.000001"}},
		{Msg: slack.Msg{Timestamp: "1234567890.000002", ThreadTimestamp: "1234567890.000001"}},
		{Msg: slack.Msg{Timestamp: "1234567890.000003", ThreadTimestamp: "1234567890.000001"}},
	}
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx       context.Context
		channelID string
		threadID  string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    []testutil.TestResult[slack.Message]
		wantErr bool
	}{
		{
			name: "returns thread messages",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx:       t.Context(),
				channelID: "C01",
				threadID:  threadMsg[0].ThreadTimestamp,
			},
			prepFn: prepTestChunk(&chunk.Chunk{Type: chunk.CThreadMessages, ChannelID: "C01", Parent: &threadMsg[0], Messages: threadMsg}),
			want:   testutil.SliceToTestResult(threadMsg),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.AllThreadMessages(tt.args.ctx, tt.args.channelID, tt.args.threadID)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.AllThreadMessages() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			sort.Slice(tt.want, func(i, j int) bool { // messages are sorted by timestamp.
				return tt.want[i].V.Timestamp < tt.want[j].V.Timestamp
			})
			testutil.AssertIterResult(t, tt.want, got)
		})
	}
}

func TestSource_CanvasMessages(t *testing.T) {
	conn := testDB(t)
	root := slack.Message{Msg: slack.Msg{Timestamp: "1234567890.000001", ThreadTimestamp: "1234567890.000001"}}
	prepTestChunk(&chunk.Chunk{
		Type:      chunk.CCanvasMessages,
		ChannelID: "CCANVAS",
		Messages:  []slack.Message{root},
	})(t, conn)

	src := &Source{conn: conn}
	it, err := src.CanvasMessages(t.Context(), "CCANVAS")
	require.NoError(t, err)
	var got []slack.Message
	for msg, err := range it {
		require.NoError(t, err)
		got = append(got, msg)
	}
	assert.Equal(t, []slack.Message{root}, got)
}

func TestSource_CanvasThreadMessages(t *testing.T) {
	conn := testDB(t)
	root := slack.Message{Msg: slack.Msg{Timestamp: "1234567890.000001", ThreadTimestamp: "1234567890.000001"}}
	reply := slack.Message{Msg: slack.Msg{Timestamp: "1234567890.000002", ThreadTimestamp: root.ThreadTimestamp, SubType: "thread_broadcast"}}
	prepTestChunk(&chunk.Chunk{
		Type:      chunk.CCanvasThreadMessages,
		ChannelID: "CCANVAS",
		ThreadTS:  root.ThreadTimestamp,
		Parent:    &root,
		Messages:  []slack.Message{root, reply},
	})(t, conn)

	src := &Source{conn: conn}
	it, err := src.CanvasThreadMessages(t.Context(), "CCANVAS", root.ThreadTimestamp)
	require.NoError(t, err)
	var got []slack.Message
	for msg, err := range it {
		require.NoError(t, err)
		got = append(got, msg)
	}
	assert.Equal(t, []slack.Message{root, reply}, got)
}

func TestSource_Sorted(t *testing.T) {
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx       context.Context
		channelID string
		desc      bool
		cb        func(ts time.Time, msg *slack.Message) error
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		wantErr bool
	}{
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			if err := s.Sorted(tt.args.ctx, tt.args.channelID, tt.args.desc, tt.args.cb); (err != nil) != tt.wantErr {
				t.Errorf("Source.Sorted() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSource_ChannelInfo(t *testing.T) {
	testChannel := slack.Channel{
		GroupConversation: slack.GroupConversation{
			Conversation: slack.Conversation{
				ID:         "C1234567890",
				Created:    1580000000,
				IsOpen:     false,
				NumMembers: 3,
			},
			Name:       "test-channel",
			Creator:    "",
			IsArchived: false,
			Members:    []string{"U01", "U02", "U03"},
		},
		IsChannel: true,
		IsGeneral: true,
		IsMember:  true,
	}

	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx       context.Context
		channelID string
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    *slack.Channel
		wantErr bool
	}{
		{
			name: "returns channel info",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx:       t.Context(),
				channelID: testChannel.ID,
			},
			prepFn: prepTestChunk(
				&chunk.Chunk{Type: chunk.CChannelInfo, Channel: &testChannel},
				&chunk.Chunk{Type: chunk.CChannelUsers, ChannelID: testChannel.ID, ChannelUsers: testChannel.Members},
			),
			want: &testChannel,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.ChannelInfo(tt.args.ctx, tt.args.channelID)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.ChannelInfo() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Source.ChannelInfo() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSource_WorkspaceInfo(t *testing.T) {
	testAuthTest := &slack.AuthTestResponse{
		URL:          "https://test.slack.com/",
		Team:         "Test Team",
		User:         "Test User",
		TeamID:       "T1234567890",
		UserID:       "U1234567890",
		EnterpriseID: "E1234567890",
		BotID:        "B1234567890",
	}
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx context.Context
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    *slack.AuthTestResponse
		wantErr bool
	}{
		{
			name: "returns workspace info",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx: t.Context(),
			},
			prepFn: prepTestChunk(&chunk.Chunk{Type: chunk.CWorkspaceInfo, WorkspaceInfo: testAuthTest}),
			want:   testAuthTest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.WorkspaceInfo(tt.args.ctx)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.WorkspaceInfo() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Source.WorkspaceInfo() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSource_AliasLifecycle(t *testing.T) {
	conn := testDB(t)
	s := &RWSource{
		Source: &Source{
			conn:     conn,
			canClose: true,
		},
	}

	alias, ok, err := s.Alias("C123")
	if err != nil {
		t.Fatalf("Source.Alias() initial error = %v, want nil", err)
	}
	if ok {
		t.Fatalf("Source.Alias() initial ok = %v, want false", ok)
	}
	if alias != "" {
		t.Fatalf("Source.Alias() initial alias = %q, want empty", alias)
	}

	if err := s.SetAlias("C123", "alpha"); err != nil {
		t.Fatalf("Source.SetAlias() error = %v, want nil", err)
	}

	alias, ok, err = s.Alias("C123")
	if err != nil {
		t.Fatalf("Source.Alias() after set error = %v, want nil", err)
	}
	if !ok {
		t.Fatalf("Source.Alias() after set ok = %v, want true", ok)
	}
	if alias != "alpha" {
		t.Fatalf("Source.Alias() after set alias = %q, want %q", alias, "alpha")
	}

	if err := s.SetAlias("C123", "beta"); err != nil {
		t.Fatalf("Source.SetAlias() update error = %v, want nil", err)
	}

	aliases, err := s.Aliases()
	if err != nil {
		t.Fatalf("Source.Aliases() error = %v, want nil", err)
	}
	if got := aliases["C123"]; got != "beta" {
		t.Fatalf("Source.Aliases()[C123] = %q, want %q", got, "beta")
	}

	if err := s.DeleteAlias("C123"); err != nil {
		t.Fatalf("Source.DeleteAlias() error = %v, want nil", err)
	}

	alias, ok, err = s.Alias("C123")
	if err != nil {
		t.Fatalf("Source.Alias() after delete error = %v, want nil", err)
	}
	if ok {
		t.Fatalf("Source.Alias() after delete ok = %v, want false", ok)
	}
	if alias != "" {
		t.Fatalf("Source.Alias() after delete alias = %q, want empty", alias)
	}

	repo := repository.NewAliasRepository()
	if _, err := repo.Get(t.Context(), conn, "C123"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("alias row still present, err = %v; want sql.ErrNoRows", err)
	}
}

func TestSource_ResumeChannelHistory(t *testing.T) {
	page := func(t *testing.T, db *DBP, channelID, timestamp string, kind chunk.ChunkType, final bool) int64 {
		t.Helper()
		p := chunk.Chunk{Type: kind, ChannelID: channelID, IsLast: final}
		if timestamp != "" {
			p.Messages = []slack.Message{{Msg: slack.Msg{Timestamp: timestamp}}}
			p.Count = 1
		}
		id, err := db.InsertChunk(t.Context(), &p)
		require.NoError(t, err)
		return id
	}

	t.Run("after dedupe", func(t *testing.T) {
		for _, mode := range []repository.MessageDedupeMode{repository.MessageDedupeExact, repository.MessageDedupeKey} {
			t.Run(string(mode), func(t *testing.T) {
				ctx, conn := t.Context(), testDB(t)
				finished, err := New(ctx, conn, SessionInfo{})
				require.NoError(t, err)
				unfinished, err := New(ctx, conn, SessionInfo{})
				require.NoError(t, err)

				const newest = "1700000000.000001"
				const terminal = "1700000000.000000"
				page(t, finished, "CBOUNDED", newest, chunk.CMessages, false)
				cutoffChunk := page(t, finished, "CBOUNDED", newest, chunk.CMessages, false)
				finalChunk := page(t, finished, "CBOUNDED", terminal, chunk.CMessages, true)
				// Newer copies in a finished session win dedupe, but only the
				// ordinary history rows establish the resume cutoff and scope.
				page(t, finished, "CBOUNDED", newest, chunk.CThreadMessages, true)
				page(t, finished, "CBOUNDED", terminal, chunk.CThreadMessages, true)
				page(t, unfinished, "CBOUNDED", newest, chunk.CMessages, false)
				page(t, unfinished, "CBOUNDED", terminal, chunk.CMessages, false)
				page(t, unfinished, "CBOUNDED", "1700000000.000002", chunk.CMessages, false)

				page(t, finished, "CCANVASOVERLAP", newest, chunk.CMessages, true)
				page(t, unfinished, "CCANVASOVERLAP", newest, chunk.CCanvasMessages, true)
				page(t, finished, "CEMPTY", "", chunk.CMessages, true)

				page(t, unfinished, "CUNFINISHED", newest, chunk.CMessages, false)
				scopeChunk := page(t, unfinished, "CUNFINISHED", newest, chunk.CMessages, false)
				page(t, unfinished, "CUNFINISHED", newest, chunk.CThreadMessages, true)
				require.NoError(t, finished.Finish())
				require.NoError(t, unfinished.Close())

				src := &Source{conn: conn}
				before, err := src.ResumeChannelHistory(ctx)
				require.NoError(t, err)
				require.Len(t, before, 4)
				require.Equal(t, newest, structures.FormatSlackTS(before["CBOUNDED"]))
				require.Equal(t, newest, structures.FormatSlackTS(before["CCANVASOVERLAP"]))
				require.Contains(t, before, "CUNFINISHED")
				require.True(t, before["CUNFINISHED"].IsZero())

				repo := repository.NewDedupeRepository(repository.WithMessageDedupeMode(mode))
				preview, err := repo.Preview(ctx, conn)
				require.NoError(t, err)
				removed, err := repo.Deduplicate(ctx, conn)
				require.NoError(t, err)
				after, err := src.ResumeChannelHistory(ctx)
				require.NoError(t, err)
				assert.Len(t, after, len(before))
				for channelID, stamp := range before {
					got, ok := after[channelID]
					assert.True(t, ok, "missing channel %s", channelID)
					assert.True(t, stamp.Equal(got), "%s: got %s, want %s", channelID, got, stamp)
				}
				assert.Equal(t, repository.DedupeStats{Messages: 6, Chunks: 4}, removed)
				assert.Equal(t, preview, removed)

				var remaining int
				require.NoError(t, conn.Get(&remaining, `SELECT COUNT(*) FROM MESSAGE WHERE CHUNK_ID = ?`, cutoffChunk))
				assert.Equal(t, 1, remaining)
				for _, id := range []int64{finalChunk, scopeChunk} {
					require.NoError(t, conn.Get(&remaining, `SELECT COUNT(*) FROM MESSAGE WHERE CHUNK_ID = ?`, id))
					assert.Zero(t, remaining)
				}
			})
		}
	})

	ctx, conn := t.Context(), testDB(t)
	finished, err := New(ctx, conn, SessionInfo{})
	require.NoError(t, err)
	unfinished, err := New(ctx, conn, SessionInfo{})
	require.NoError(t, err)

	page(t, finished, "CBOUNDED", "1700000000.000001", chunk.CMessages, false)
	page(t, finished, "CBOUNDED", "1700000000.000000", chunk.CMessages, true)
	page(t, finished, "CEMPTY", "", chunk.CMessages, true)
	page(t, finished, "CNOFINAL", "1710000000.000003", chunk.CMessages, false)
	page(t, finished, "CHIDDEN", "1720000000.000004", chunk.CCanvasMessages, true)
	page(t, unfinished, "CBOUNDED", "1730000000.000005", chunk.CMessages, true)
	page(t, unfinished, "CUNFINISHED", "1740000000.000006", chunk.CMessages, true)
	require.NoError(t, finished.Finish())
	require.NoError(t, unfinished.Close())

	src := &Source{conn: conn}
	got, err := src.ResumeChannelHistory(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 4)
	assert.Equal(t, "1700000000.000001", structures.FormatSlackTS(got["CBOUNDED"]))
	for _, channel := range []string{"CEMPTY", "CNOFINAL", "CUNFINISHED"} {
		stamp, ok := got[channel]
		assert.True(t, ok, channel)
		assert.True(t, stamp.IsZero(), channel)
	}
}

func TestSource_ResumeThreadMessage(t *testing.T) {
	const parentTS = "1700000000.000001"
	const otherParentTS = "1700000000.000002"
	const replyTS = "1700000000.000003"
	const parentID = 1700000000000001
	const replyID = 1700000000000003

	msg := func(ts, parent, text string) slack.Message {
		return slack.Message{Msg: slack.Msg{Type: "message", Timestamp: ts, ThreadTimestamp: parent, Text: text}}
	}
	newSession := func(t *testing.T, conn *sqlx.DB) *DBP {
		t.Helper()
		db, err := New(t.Context(), conn, SessionInfo{})
		require.NoError(t, err)
		return db
	}
	insert := func(t *testing.T, db *DBP, kind chunk.ChunkType, channel string, threadOnly bool, message slack.Message) int64 {
		t.Helper()
		id, err := db.InsertChunk(t.Context(), &chunk.Chunk{
			Type: kind, ChannelID: channel, ThreadOnly: threadOnly, Messages: []slack.Message{message}, Count: 1,
		})
		require.NoError(t, err)
		return id
	}
	t.Run("newest ordinary reply in the channel and thread", func(t *testing.T) {
		conn := testDB(t)
		src := &Source{conn: conn}
		finished := newSession(t, conn)
		insert(t, finished, chunk.CThreadMessages, "COWNER", false, msg(replyTS, parentTS, "older reply"))
		insert(t, finished, chunk.CThreadMessages, "COWNER", false, msg(replyTS, parentTS, "latest reply"))
		insert(t, finished, chunk.CThreadMessages, "COWNER", false, msg(replyTS, otherParentTS, "wrong parent"))
		insert(t, finished, chunk.CThreadMessages, "COTHER", false, msg(replyTS, parentTS, "wrong channel"))
		insert(t, finished, chunk.CMessages, "COWNER", false, msg(replyTS, parentTS, "channel copy"))
		insert(t, finished, chunk.CCanvasThreadMessages, "COWNER", false, msg(replyTS, parentTS, "canvas copy"))
		require.NoError(t, finished.Finish())

		got, err := src.ResumeThreadMessage(t.Context(), "COWNER", parentID, replyID)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "latest reply", got.Text)
		got, err = src.ResumeThreadMessage(t.Context(), "CMISSING", parentID, replyID)
		require.NoError(t, err)
		assert.Nil(t, got)

		unfinished := newSession(t, conn)
		insert(t, unfinished, chunk.CThreadMessages, "COWNER", true, msg(replyTS, parentTS, "unfinished reply"))
		require.NoError(t, unfinished.Close())
		got, err = src.ResumeThreadMessage(t.Context(), "COWNER", parentID, replyID)
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("deleted search copy permits a later canonical fetch", func(t *testing.T) {
		conn := testDB(t)
		src := &Source{conn: conn}
		fallback := newSession(t, conn)
		parent := msg(parentTS, parentTS, "")
		reply := msg(replyTS, parentTS, "recovered from search")
		for _, message := range []slack.Message{parent, reply} {
			message.SubType, message.DeletedTimestamp = slack.MsgSubTypeMessageDeleted, message.Timestamp
			insert(t, fallback, chunk.CThreadMessages, "COWNER", true, message)
		}
		require.NoError(t, fallback.Finish())
		for _, messageID := range []int64{parentID, replyID} {
			got, err := src.ResumeThreadMessage(t.Context(), "COWNER", parentID, messageID)
			require.NoError(t, err)
			assert.Nil(t, got)
		}

		canonical := newSession(t, conn)
		insert(t, canonical, chunk.CThreadMessages, "COWNER", true, msg(parentTS, parentTS, "canonical parent"))
		insert(t, canonical, chunk.CThreadMessages, "COWNER", true, msg(replyTS, parentTS, "canonical reply"))
		require.NoError(t, canonical.Finish())
		got, err := src.ResumeThreadMessage(t.Context(), "COWNER", parentID, replyID)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, "canonical reply", got.Text)
	})

	t.Run("parent requires reply evidence from the same fetch class", func(t *testing.T) {
		conn := testDB(t)
		src := &Source{conn: conn}
		previous := newSession(t, conn)
		reply := msg(replyTS, parentTS, "reply")
		insert(t, previous, chunk.CThreadMessages, "CFALLBACK", true, reply)
		require.NoError(t, previous.Finish())

		finished := newSession(t, conn)
		parent := msg(parentTS, parentTS, "parent")
		insert(t, finished, chunk.CThreadMessages, "CFALLBACK", true, parent)
		insert(t, finished, chunk.CThreadMessages, "CFALLBACK", false, reply)
		insert(t, finished, chunk.CCanvasThreadMessages, "CFALLBACK", true, reply)
		insert(t, finished, chunk.CThreadMessages, "COTHER", true, reply)
		insert(t, finished, chunk.CThreadMessages, "CFALLBACK", true, msg(replyTS, otherParentTS, "other reply"))

		legacyChunk := insert(t, finished, chunk.CThreadMessages, "CLEGACY", false, parent)
		insert(t, finished, chunk.CThreadMessages, "CLEGACY", false, reply)
		_, err := conn.Exec("UPDATE CHUNK SET THREAD_ONLY = NULL WHERE ID = ?", legacyChunk)
		require.NoError(t, err)

		placeholder := slack.Message{Msg: slack.Msg{Timestamp: parentTS, ThreadTimestamp: parentTS}}
		insert(t, finished, chunk.CThreadMessages, "CPLACEHOLDER", true, placeholder)
		insert(t, finished, chunk.CThreadMessages, "CPLACEHOLDER", true, reply)
		require.NoError(t, finished.Finish())

		for _, channel := range []string{"CFALLBACK", "CPLACEHOLDER"} {
			got, err := src.ResumeThreadMessage(t.Context(), channel, parentID, parentID)
			require.NoError(t, err)
			assert.Nil(t, got, channel)
		}
		got, err := src.ResumeThreadMessage(t.Context(), "CLEGACY", parentID, parentID)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, parent.Text, got.Text)
	})
}

func TestSource_Latest(t *testing.T) {
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx context.Context
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    map[structures.SlackLink]time.Time
		wantErr bool
	}{
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := s.Latest(tt.args.ctx)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.Latest() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Source.Latest() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSource_ToChunk(t *testing.T) {
	type fields struct {
		// conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx context.Context
		// e      chunk.Encoder
		sessID int64
	}
	tests := []struct {
		name     string
		fields   fields
		args     args
		prepFn   utilityFunc
		expectFn func(me *mock_chunk.MockEncoder)
		wantErr  bool
	}{
		{
			name: "encodes chunk",
			fields: fields{
				canClose: true,
			},
			args: args{
				ctx:    t.Context(),
				sessID: 1,
			},
			prepFn: func(t *testing.T, conn repository.PrepareExtContext) {
				prepChunk(chunk.CMessages)(t, conn)
				mr := repository.NewMessageRepository()
				dbm1, _ := repository.NewDBMessage(1, 0, "C12345", testMsg1)
				dbm2, _ := repository.NewDBMessage(1, 1, "C12345", testMsg2)
				if err := mr.Insert(t.Context(), conn, dbm1, dbm2); err != nil {
					t.Error(err)
				}
			},
			expectFn: func(me *mock_chunk.MockEncoder) {
				me.EXPECT().Encode(gomock.Any(), gomock.Any()).Return(nil).Times(1)
			},
		},
		{
			name:   "encode error",
			fields: fields{},
			args: args{
				ctx:    t.Context(),
				sessID: 1,
			},
			prepFn: func(t *testing.T, conn repository.PrepareExtContext) {
				prepChunk(chunk.CMessages)(t, conn)
				mr := repository.NewMessageRepository()
				dbm1, _ := repository.NewDBMessage(1, 0, "C12345", testMsg1)
				dbm2, _ := repository.NewDBMessage(1, 1, "C12345", testMsg2)
				if err := mr.Insert(t.Context(), conn, dbm1, dbm2); err != nil {
					t.Error(err)
				}
			},
			expectFn: func(me *mock_chunk.MockEncoder) {
				me.EXPECT().Encode(gomock.Any(), gomock.Any()).Return(assert.AnError).Times(1)
			},
			wantErr: true,
		},
		{
			name:   "no such session",
			fields: fields{},
			args: args{
				ctx:    t.Context(),
				sessID: 2,
			},
			prepFn: func(t *testing.T, conn repository.PrepareExtContext) {
				prepChunk(chunk.CMessages)(t, conn)
				mr := repository.NewMessageRepository()
				dbm1, _ := repository.NewDBMessage(1, 0, "C12345", testMsg1)
				dbm2, _ := repository.NewDBMessage(1, 1, "C12345", testMsg2)
				if err := mr.Insert(t.Context(), conn, dbm1, dbm2); err != nil {
					t.Error(err)
				}
			},
			wantErr: true,
		},
		{
			name: "invalid session id",
			fields: fields{
				canClose: true,
			},
			args: args{
				ctx:    t.Context(),
				sessID: 0,
			},
			prepFn: func(t *testing.T, conn repository.PrepareExtContext) {
				prepChunk(chunk.CMessages)(t, conn)
				mr := repository.NewMessageRepository()
				dbm1, _ := repository.NewDBMessage(1, 0, "C12345", testMsg1)
				dbm2, _ := repository.NewDBMessage(1, 1, "C12345", testMsg2)
				if err := mr.Insert(t.Context(), conn, dbm1, dbm2); err != nil {
					t.Error(err)
				}
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			me := mock_chunk.NewMockEncoder(ctrl)
			if tt.expectFn != nil {
				tt.expectFn(me)
			}
			src := &Source{
				conn:     testPersistentDB(t),
				canClose: tt.fields.canClose,
			}
			if tt.prepFn != nil {
				tt.prepFn(t, src.conn)
			}
			if err := src.ToChunk(tt.args.ctx, me, tt.args.sessID); (err != nil) != tt.wantErr {
				t.Errorf("Source.ToChunk() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSource_Sessions(t *testing.T) {
	testCreatedAt := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	testUpdatedAt := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	sessions := []repository.Session{
		{ID: 1, CreatedAt: testCreatedAt, UpdatedAt: testUpdatedAt, Mode: "test"},
		{ID: 2, CreatedAt: testCreatedAt, UpdatedAt: testUpdatedAt, Mode: "test"},
		{ID: 3, CreatedAt: testCreatedAt, UpdatedAt: testUpdatedAt, Mode: "test"},
	}
	type fields struct {
		conn     *sqlx.DB
		canClose bool
	}
	type args struct {
		ctx context.Context
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		prepFn  utilityFunc
		want    []repository.Session
		wantErr bool
	}{
		{
			name: "returns sessions",
			fields: fields{
				conn:     testDB(t),
				canClose: true,
			},
			args: args{
				ctx: t.Context(),
			},
			prepFn: func(t *testing.T, ec repository.PrepareExtContext) {
				sr := repository.NewSessionRepository()
				for _, s := range sessions {
					if _, err := sr.Insert(t.Context(), ec, &s); err != nil {
						t.Error(err)
					}
				}
			},
			want:    sessions,
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepFn != nil {
				tt.prepFn(t, tt.fields.conn)
			}
			src := &Source{
				conn:     tt.fields.conn,
				canClose: tt.fields.canClose,
			}
			got, err := src.Sessions(tt.args.ctx)
			if (err != nil) != tt.wantErr {
				t.Errorf("Source.Sessions() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}
