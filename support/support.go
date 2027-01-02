package support

import (
	"context"
	"fmt"
	"log"

	"github.com/breez/server/auth"
	breezrpc "github.com/breez/server/breez"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Server implements support grpc functions
type Server struct {
	breezrpc.UnimplementedSupportServer
	getStatus     func() (string, error)
	DBLSPFullList func(keys []string) ([]string, []string, error)
}

func NewServer(getStatus func() (string, error),
	DBLSPFullList func(keys []string) ([]string, []string, error)) *Server {
	return &Server{
		getStatus:     getStatus,
		DBLSPFullList: DBLSPFullList,
	}
}

func (s *Server) BreezStatus(ctx context.Context, in *breezrpc.BreezStatusRequest) (*breezrpc.BreezStatusReply, error) {
	if _, err := s.validateRequest(ctx); err != nil {
		return nil, err
	}
	status, err := s.getStatus()
	if err != nil {
		log.Printf("s.getStatus() error: %v", err)
		return nil, fmt.Errorf("breezstatus error")
	}
	log.Printf("BreezStatus: %v", status)
	return &breezrpc.BreezStatusReply{
		Status: breezrpc.BreezStatusReply_BreezStatus(breezrpc.BreezStatusReply_BreezStatus_value[status]),
	}, nil
}

func (s *Server) validateRequest(ctx context.Context) ([]string, error) {
	keys := auth.GetHeaderKeys(ctx)
	active, _, err := s.DBLSPFullList(keys)
	if err != nil {
		log.Printf("Error in DBLSPList(%#v): %v", keys, err)
		return []string{}, status.Errorf(codes.PermissionDenied, "Not authorized")
	}
	if len(active) == 0 {
		log.Printf("No lsps found: %#v", keys)
		return []string{}, status.Errorf(codes.PermissionDenied, "Not authorized")
	}
	return keys, nil
}
