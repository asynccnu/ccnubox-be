package grpc

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/asynccnu/ccnubox-be/be-library/repository/dao"
	"github.com/asynccnu/ccnubox-be/be-library/service"
	v1 "github.com/asynccnu/ccnubox-be/common/api/gen/proto/library/v1"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestDeleteOwnCommentGRPCOwnership(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "comments.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	// Simulate a case-insensitive MySQL username collation to ensure a
	// different opaque student ID cannot match merely by changing case.
	if err := db.Exec(`CREATE TABLE comments (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		seat_id TEXT NOT NULL,
		username TEXT COLLATE NOCASE NOT NULL,
		content TEXT NOT NULL,
		rating INTEGER NOT NULL,
		created_at DATETIME
	)`).Error; err != nil {
		t.Fatal(err)
	}

	listener := bufconn.Listen(1 << 20)
	server := gogrpc.NewServer()
	NewLibraryGrpcService(nil, nil, service.NewCommentService(dao.NewCommentDAO(db)), nil).Register(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := gogrpc.NewClient("passthrough:///local-comment-test",
		gogrpc.WithTransportCredentials(insecure.NewCredentials()),
		gogrpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := v1.NewLibraryServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Use real creation RPC so the stored ownership is the same as production.
	if _, err := client.CreateComment(ctx, &v1.CreateCommentReq{
		SeatId: "42", Username: "OwnerA", Content: "fixture", Rating: 5,
	}); err != nil {
		t.Fatal(err)
	}
	assertPresent := func(want bool) int64 {
		t.Helper()
		comments, err := client.GetComments(ctx, &v1.ID{Id: 42})
		if err != nil {
			t.Fatal(err)
		}
		if !want && len(comments.GetComment()) == 0 {
			return 0
		}
		if !want || len(comments.GetComment()) != 1 || comments.GetComment()[0].GetUsername() != "OwnerA" {
			t.Fatalf("unexpected comments: %v", comments)
		}
		return comments.GetComment()[0].GetId()
	}
	id := assertPresent(true)

	// A stale BFF cannot reach an unguarded ID-only RPC during rolling deployment.
	err = conn.Invoke(ctx, "/library.v1.LibraryService/DeleteComment", &v1.ID{Id: id}, &v1.Resp{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("legacy RPC status=%v, want Unimplemented", err)
	}
	assertPresent(true)

	for _, tc := range []struct {
		name  string
		id    int64
		owner string
		code  codes.Code
	}{
		{"non-owner", id, "OtherB", codes.PermissionDenied},
		{"case-variant", id, "ownera", codes.PermissionDenied},
		{"missing operator", id, "", codes.Unauthenticated},
		{"non-canonical operator", id, " OwnerA ", codes.Unauthenticated},
		{"missing comment", id + 1, "OwnerA", codes.PermissionDenied},
		{"invalid id", 0, "OwnerA", codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.DeleteOwnComment(ctx, &v1.DeleteCommentReq{Id: tc.id, OperatorStudentId: tc.owner})
			if status.Code(err) != tc.code {
				t.Fatalf("RPC status=%v, want %v", err, tc.code)
			}
			assertPresent(true)
		})
	}
	resp, err := client.DeleteOwnComment(ctx, &v1.DeleteCommentReq{Id: id, OperatorStudentId: "OwnerA"})
	if err != nil || resp.GetMessage() != "success" {
		t.Fatalf("owner deletion: response=%v error=%v", resp, err)
	}
	assertPresent(false)
}
