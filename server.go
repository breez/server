package main

// To generate breez/breez.pb.go run:
// protoc -I breez --go_out=./breez/ --go_opt=paths=source_relative  --go-grpc_out=./breez/ --go-grpc_opt=paths=source_relative breez/breez.proto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"github.com/breez/server/auth"
	"github.com/breez/server/breez"
	"github.com/breez/server/liquid"
	"github.com/breez/server/lsp"
	"github.com/breez/server/ratelimit"
	"github.com/breez/server/signer"
	"github.com/breez/server/sparkroster"
	"github.com/breez/server/support"
	"github.com/breez/server/swapd"
	"github.com/breez/server/swapper"
	"github.com/btcsuite/btcd/chaincfg"
	grpc_middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	grpc_recovery "github.com/grpc-ecosystem/go-grpc-middleware/recovery"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/chainrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lnrpc/submarineswaprpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/rs/cors"

	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

const (
	imageDimensionLength = 200
	channelAmount        = 1000000
	liquidAPIPrefix      = "/liquid/api"
)

var client, ssClient lnrpc.LightningClient
var subswapClient submarineswaprpc.SubmarineSwapperClient
var walletKitClient, ssWalletKitClient walletrpc.WalletKitClient
var chainNotifierClient chainrpc.ChainNotifierClient
var ssRouterClient routerrpc.RouterClient
var network *chaincfg.Params

var swapperServer *swapper.Server

// server is used to implement breez.InvoicerServer and breez.PosServer
type server struct {
	breez.UnimplementedInvoicerServer
	breez.UnimplementedPosServer
	breez.UnimplementedInformationServer
	breez.UnimplementedCardOrdererServer
	breez.UnimplementedFundManagerServer
	breez.UnimplementedCTPServer
	breez.UnimplementedSyncNotifierServer
	breez.UnimplementedPushTxNotifierServer
	breez.UnimplementedInactiveNotifierServer
	breez.UnimplementedNodeInfoServer
	chainApiServers     []*breez.ChainApiServersReply_ChainAPIServer
	orchestraBaseURL    string
	orchestraApiKey     string
	orchestraCustomKeys map[string]string
}

// RegisterDevice implements breez.InvoicerServer
func (s *server) RegisterDevice(ctx context.Context, in *breez.RegisterRequest) (*breez.RegisterReply, error) {
	if in.LightningID != "" {
		nodeID, err := hex.DecodeString(in.LightningID)
		if err != nil {
			log.Printf("hex.DecodeString(%v) error: %v", in.LightningID, err)
			return nil, fmt.Errorf("hex.DecodeString(%v) error: %w", in.LightningID, err)
		}
		err = deviceNode(nodeID, in.DeviceID)
		if err != nil {
			log.Printf("deviceNode(%x, %v) error: %v", nodeID, in.DeviceID, err)
			return nil, fmt.Errorf("deviceNode(%x, %v) error: %w", nodeID, in.DeviceID, err)
		}
	}
	return &breez.RegisterReply{BreezID: in.DeviceID}, nil
}

func (s *server) UploadLogo(ctx context.Context, in *breez.UploadFileRequest) (*breez.UploadFileReply, error) {

	//validate png image
	fileDataReader := bytes.NewReader(in.Content)
	img, err := png.Decode(fileDataReader)
	if err != nil {
		log.Println("Failes to decode image", err)
		return nil, status.Errorf(codes.InvalidArgument, "Image must be of type png")
	}

	//validate image size
	imageMaxBounds := img.Bounds().Max
	if imageMaxBounds.X != imageDimensionLength || imageMaxBounds.Y != imageDimensionLength {
		log.Println("Image not in right required dimensions", imageMaxBounds)
		return nil, status.Errorf(codes.InvalidArgument, "Image size must be 200 X 200 pixels")
	}

	//hash content and calculate file path
	fileHash := sha256.Sum256(in.Content)
	hashHex := hex.EncodeToString(fileHash[0:])
	objectPath := fmt.Sprintf("%v/%v/%v.png", hashHex[:4], hashHex[4:8], hashHex[8:])

	gcContext := context.Background()
	gcCredsFile := os.Getenv("GOOGLE_CLOUD_SERVICE_FILE")
	gcBucketName := os.Getenv("GOOGLE_CLOUD_IMAGES_BUCKET_NAME")
	gcClient, err := storage.NewClient(gcContext, option.WithCredentialsFile(gcCredsFile))

	if err != nil {
		log.Println("Failed to create google cloud client", err)
		return nil, status.Errorf(codes.Internal, "Failed to save image")
	}
	bucket := gcClient.Bucket(gcBucketName)
	obj := bucket.Object(objectPath)

	writer := obj.NewWriter(gcContext)
	if _, err := writer.Write(in.Content); err != nil {
		log.Println("Failed to write to bucket stream", err)
		return nil, status.Errorf(codes.Internal, "Failed to save image")
	}

	if err := writer.Close(); err != nil {
		log.Println("Failed to close bucket stream", err)
		return nil, status.Errorf(codes.Internal, "Failed to save image")
	}

	if err := obj.ACL().Set(gcContext, storage.AllUsers, storage.RoleReader); err != nil {
		log.Println("Failed to set read permissions on object", err)
		return nil, status.Errorf(codes.Internal, "Failed to save image")
	}

	objAttrs, err := obj.Attrs(gcContext)
	if err != nil {
		log.Println("Failed read object attributes", err)
		return nil, status.Errorf(codes.Internal, "Failed to save image")
	}

	log.Println("Succesfully uploaded image", objAttrs.MediaLink)
	return &breez.UploadFileReply{Url: objAttrs.MediaLink}, nil
}

func (s *server) AddFundInit(ctx context.Context, in *breez.AddFundInitRequest) (*breez.AddFundInitReply, error) {
	return swapperServer.AddFundInitLegacy(ctx, in)
}

func (s *server) AddFundStatus(ctx context.Context, in *breez.AddFundStatusRequest) (*breez.AddFundStatusReply, error) {
	return swapperServer.AddFundStatus(ctx, in)
}

func (s *server) GetSwapPayment(ctx context.Context, in *breez.GetSwapPaymentRequest) (*breez.GetSwapPaymentReply, error) {
	return swapperServer.GetSwapPaymentLegacy(ctx, in)
}

// RegisterDevice implements breez.InvoicerServer
func (s *server) Order(ctx context.Context, in *breez.OrderRequest) (*breez.OrderReply, error) {
	return &breez.OrderReply{}, nil
}

// InactiveNotify send a notification to an inactive nodeid
func (s *server) InactiveNotify(ctx context.Context, in *breez.InactiveNotifyRequest) (*breez.InactiveNotifyResponse, error) {
	data := make(map[string]string)
	token, err := getDeviceToken(in.Pubkey)
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, fmt.Errorf("Unknown nodeID: %v", in.Pubkey)
	}
	body := fmt.Sprintf("You haven't made any payments with Breez for %v days, so your LSP might have to close your channels. Open Breez for more information.", in.Days)
	err = notifyAlertMessage("Inactive Channels", body, data, token)
	if err != nil {
		return nil, err
	}
	return &breez.InactiveNotifyResponse{}, nil
}

func (s *server) RegisterTransactionConfirmation(ctx context.Context, in *breez.RegisterTransactionConfirmationRequest) (*breez.RegisterTransactionConfirmationResponse, error) {
	var notifyType string
	if in.NotificationType == breez.RegisterTransactionConfirmationRequest_READY_RECEIVE_PAYMENT {
		notifyType = receivePaymentType
	}
	if in.NotificationType == breez.RegisterTransactionConfirmationRequest_CHANNEL_OPENED {
		notifyType = channelOpenedType
	}
	if notifyType == "" {
		return nil, errors.New("Invalid notification type")
	}
	err := registerTransacionConfirmation(in.TxID, in.NotificationToken, notifyType)
	if err != nil {
		return nil, err
	}
	return &breez.RegisterTransactionConfirmationResponse{}, nil
}

func (s *server) RegisterPeriodicSync(ctx context.Context, in *breez.RegisterPeriodicSyncRequest) (*breez.RegisterPeriodicSyncResponse, error) {
	if err := registerSyncNotification(in.NotificationToken); err != nil {
		return nil, err
	}
	return &breez.RegisterPeriodicSyncResponse{}, nil
}

func (s *server) ChainApiServers(ctx context.Context, in *breez.ChainApiServersRequest) (*breez.ChainApiServersReply, error) {
	return &breez.ChainApiServersReply{Servers: s.chainApiServers}, nil
}

// OrchestraConfig returns the Flashnet Orchestra (cross-chain) base URL and API
// key for the calling client. The key is served dynamically so it can be
// rotated and revoked without an SDK release. Unauthenticated callers receive
// the default key. Callers that send a valid Breez client certificate (base64
// DER) in the gRPC authorization metadata get the custom key mapped to the
// certificate serial, if one is configured.
func (s *server) OrchestraConfig(ctx context.Context, in *breez.OrchestraConfigRequest) (*breez.OrchestraConfigReply, error) {
	apiKey := s.orchestraApiKey
	if serial, ok := auth.ClientSerial(ctx); ok {
		if custom, found := s.orchestraCustomKeys[serial]; found {
			apiKey = custom
		}
	}
	return &breez.OrchestraConfigReply{
		BaseUrl: s.orchestraBaseURL,
		ApiKey:  apiKey,
	}, nil
}

func recoveryHandler(p interface{}) error {
	log.Printf("panic recovered in gRPC handler: %v\n%s", p, debug.Stack())
	return status.Errorf(codes.Internal, "internal error")
}

func main() {

	switch os.Getenv("NETWORK") {
	case "simnet":
		network = &chaincfg.SimNetParams
	case "testnet":
		network = &chaincfg.TestNet3Params
	default:
		network = &chaincfg.MainNetParams
	}

	lisGRPC, err := net.Listen("tcp", os.Getenv("GRPC_LISTEN_ADDRESS"))
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}

	lisHTTP, err := net.Listen("tcp", os.Getenv("HTTP_LISTEN_ADDRESS"))
	if err != nil {
		log.Fatalf("Failed to listen: %v", err)
	}
	liquidEsploraBaseURL, err := url.Parse(os.Getenv("LIQUID_ESPLORA_API_BASE_URL"))
	if err != nil {
		log.Fatalf("Failed to parse %v: %v", os.Getenv("LIQUID_ESPLORA_API_BASE_URL"), err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/fees/v1/btc-fee-estimates.json", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(feeEstimates))
	})

	mux.HandleFunc("/api/jwt", auth.AuthenticatedHandler("", http.HandlerFunc(auth.JWTHandler), nil))
	mux.HandleFunc("POST /api/spark-roster-token", sparkroster.TokenHandler("breez.technology", os.Getenv("JWT_PRIVATE_KEY"), os.Getenv("SPARK_ROSTER_TOKEN_SECRET")))
	mux.HandleFunc("/api/crl", http.HandlerFunc(auth.CRLHandler))
	var chainApiServers []*breez.ChainApiServersReply_ChainAPIServer
	json.Unmarshal([]byte(os.Getenv("CHAIN_API_SERVERS")), &chainApiServers)
	broadcastProxy := httputil.NewSingleHostReverseProxy(liquidEsploraBaseURL)
	mux.HandleFunc(fmt.Sprint("POST ", liquidAPIPrefix, "/tx"), liquid.BroadcastHandler(chainApiServers, liquidAPIPrefix, broadcastProxy, liquidEsploraBaseURL))
	simpleProxy := httputil.NewSingleHostReverseProxy(liquidEsploraBaseURL)
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/fee-estimates"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/server_recipient"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/tx/{txid}/hex"), liquid.UnauthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/tx/{txid}/raw"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/tx/{txid}/status"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/v1/waterfalls"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/v1/server_recipient"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/v2/waterfalls"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/blocks/tip/hash"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/blocks/tip/height"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/block/{hash}"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/block/{hash}/raw"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/block/{hash}/header"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/block/{hash}/txids"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/block/{hash}/status"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/block-height/{height}"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/scripthash/{hash}"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/address/{address}"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/scripthash/{hash}/txs"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/address/{address}/txs"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/scripthash/{hash}/utxo"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	mux.HandleFunc(fmt.Sprint("GET ", liquidAPIPrefix, "/address/{address}/utxo"), auth.AuthenticatedHandler(liquidAPIPrefix, simpleProxy, liquidEsploraBaseURL))
	handler := cors.AllowAll().Handler(mux)
	HTTPServer := &http.Server{
		Handler:        handler,
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   10 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}
	go HTTPServer.Serve(lisHTTP)

	if adminAddr := os.Getenv("HTTP_ADMIN_LISTEN_ADDRESS"); adminAddr != "" {
		host, _, err := net.SplitHostPort(adminAddr)
		if err != nil {
			log.Fatalf("Invalid HTTP_ADMIN_LISTEN_ADDRESS: %v", err)
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			log.Fatalf("HTTP_ADMIN_LISTEN_ADDRESS must be a loopback address, got %s", adminAddr)
		}
		adminLis, err := net.Listen("tcp", adminAddr)
		if err != nil {
			log.Fatalf("Failed to listen on admin address: %v", err)
		}
		adminMux := http.NewServeMux()
		adminMux.HandleFunc("/admin/reload-crl", auth.ReloadCRLHandler)
		adminServer := &http.Server{
			Handler:        adminMux,
			ReadTimeout:    10 * time.Second,
			WriteTimeout:   10 * time.Second,
			MaxHeaderBytes: 1 << 20,
		}
		go adminServer.Serve(adminLis)
	}

	// Creds file to connect to LND gRPC
	cp := x509.NewCertPool()
	if !cp.AppendCertsFromPEM([]byte(strings.Replace(os.Getenv("LND_CERT"), "\\n", "\n", -1))) {
		log.Fatalf("credentials: failed to append certificates")
	}
	creds := credentials.NewClientTLSFromCert(cp, "")

	// Address of an LND instance
	conn, err := grpc.Dial(os.Getenv("LND_ADDRESS"), grpc.WithTransportCredentials(creds))
	if err != nil {
		log.Fatalf("Failed to connect to LND gRPC: %v", err)
	}
	defer conn.Close()
	client = lnrpc.NewLightningClient(conn)
	walletKitClient = walletrpc.NewWalletKitClient(conn)
	chainNotifierClient = chainrpc.NewChainNotifierClient(conn)

	ssCp := x509.NewCertPool()
	if !ssCp.AppendCertsFromPEM([]byte(strings.Replace(os.Getenv("SUBSWAPPER_LND_CERT"), "\\n", "\n", -1))) {
		log.Fatalf("credentials: failed to append certificates")
	}
	ssCreds := credentials.NewClientTLSFromCert(ssCp, "")
	// Address of an LND instance
	subswapConn, err := grpc.Dial(os.Getenv("SUBSWAPPER_LND_ADDRESS"), grpc.WithTransportCredentials(ssCreds), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(128*1024*1024)))
	if err != nil {
		log.Fatalf("Failed to connect to LND gRPC: %v", err)
	}
	defer subswapConn.Close()
	ssClient = lnrpc.NewLightningClient(subswapConn)
	subswapClient = submarineswaprpc.NewSubmarineSwapperClient(subswapConn)
	ssWalletKitClient = walletrpc.NewWalletKitClient(subswapConn)
	ssRouterClient = routerrpc.NewRouterClient(subswapConn)

	ctx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", os.Getenv("LND_MACAROON_HEX"))
	go subscribeTransactions(ctx, client)
	go handlePastTransactions(ctx, client)
	go subscribeChannelAcceptor(ctx, client, os.Getenv("LND_CHANNEL_ACCEPTOR"))

	ssCtx := metadata.AppendToOutgoingContext(context.Background(), "macaroon", os.Getenv("SUBSWAPPER_LND_MACAROON_HEX"))
	go subscribeTransactions(ssCtx, ssClient)
	go handlePastTransactions(ssCtx, ssClient)
	go subscribeChannelAcceptor(ssCtx, ssClient, os.Getenv("SUBSWAPPER_LND_CHANNEL_ACCEPTOR"))

	startFeeEstimates()

	err = redisConnect()
	if err != nil {
		log.Fatalf("redisConnect error: %v", err)
	}
	go deliverSyncNotifications()

	err = pgConnect()
	if err != nil {
		log.Fatalf("pgConnect error: %v", err)
	}
	go registerPastBoltzReverseSwapTxNotifications()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	redeemer := swapper.NewRedeemer(ssClient, ssRouterClient, subswapClient,
		updateSubswapTxid, updateSubswapPreimage, getInProgressRedeems,
		setSubswapConfirmed)
	redeemer.Start(ctx)

	lsp.InitLSP()

	proxyAddress := os.Getenv("PROXY_ADDRESS")
	s := grpc.NewServer(
		grpc_middleware.WithUnaryServerChain(
			grpc_recovery.UnaryServerInterceptor(grpc_recovery.WithRecoveryHandler(recoveryHandler)),
			auth.UnaryMultiAuth("/breez.PublicChannelOpener/", os.Getenv("PUBLIC_CHANNEL_TOKENS")),
			auth.UnaryAuth("/breez.InactiveNotifier/", os.Getenv("INACTIVE_NOTIFIER_TOKEN")),
			auth.UnaryClientCertSerial("/breez.Information/OrchestraConfig"),
			auth.UnaryClientCertSerial("/breez.Signer/SignUrl"),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Invoicer/RegisterDevice", 3, 10, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Invoicer/RegisterDevice", 100, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Invoicer/SendInvoice", 3, 100, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Invoicer/SendInvoice", 100, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.CardOrderer/Order", 3, 10, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.CardOrderer/Order", 100, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Pos/RegisterDevice", 10, 20, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Pos/RegisterDevice", 100, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Pos/UploadLogo", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Pos/UploadLogo", 10000, 100000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Information/Ping", 10000, 100000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Information/Ping", 100000, 10000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Information/Rates", 10000, 100000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Information/Rates", 100000, 10000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Information/ReceiverInfo", 10000, 100000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Information/ReceiverInfo", 100000, 10000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Information/ChainApiServers", 10000, 100000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Information/ChainApiServers", 100000, 10000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Information/OrchestraConfig", 10000, 100000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Information/OrchestraConfig", 100000, 10000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.FundManager/UpdateChannelPolicy", 1000, 100000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.FundManager/UpdateChannelPolicy", 100000, 1000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.FundManager/AddFundInit", 20, 200, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.FundManager/AddFundInit", 1000, 100000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.FundManager/AddFundStatus", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.FundManager/AddFundStatus", 1000, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.FundManager/RemoveFund", 3, 10, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.FundManager/RemoveFund", 100, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.FundManager/RedeemRemovedFunds", 10, 100, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.FundManager/RedeemRemovedFunds", 100, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.FundManager/GetSwapPayment", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.FundManager/GetSwapPayment", 1000, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.FundManager/RegisterTransactionConfirmation", 10, 100, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.FundManager/RegisterTransactionConfirmation", 100, 10000, 86400),

			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Swapper/AddFundInit", 20, 200, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Swapper/AddFundInit", 1000, 100000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Swapper/AddFundStatus", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Swapper/AddFundStatus", 1000, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Swapper/GetSwapPayment", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Swapper/GetSwapPayment", 1000, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Swapper/GetReverseRoutingNode", 10000, 100000, 7200),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Swapper/GetReverseRoutingNode", 10000, 100000, 7200),

			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.CTP/JoinCTPSession", 1000, 10000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.CTP/JoinCTPSession", 1000, 100000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.CTP/TerminateCTPSession", 1000, 10000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.CTP/TerminateCTPSession", 1000, 100000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.ChannelOpener/LSPList", 10000, 10000000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.ChannelOpener/LSPList", 10000, 10000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.ChannelOpener/LSPFullList", 10000, 10000000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.ChannelOpener/LSPFullList", 10000, 10000000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.PushTxNotifier/RegisterTxNotification", 10, 10000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.PushTxNotifier/RegisterTxNotification", 1000, 1000, 86400),

			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez/InactiveNotifier/InactiveNotify", 1000, 10000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez/InactiveNotifier/InactiveNotify", 1000, 1000, 86400),

			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.NodeInfo/SetNodeInfo", 1000, 10000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.NodeInfo/SetNodeInfo", 1000, 100000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.NodeInfo/GetNodeInfo", 1000, 10000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.NodeInfo/GetNodeInfo", 1000, 100000, 86400),

			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Signer/SignUrl", 10000, 10000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Signer/SignUrl", 10000, 100000, 86400),

			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Support/ReportPaymentFailure", 10, 20, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Support/ReportPaymentFailure", 100, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.Support/BreezStatus", 100, 2000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.Support/BreezStatus", 1000, 100000, 86400),

			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.TaprootSwapper/CreateSwap", 20, 200, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.TaprootSwapper/CreateSwap", 1000, 100000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.TaprootSwapper/PaySwap", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.TaprootSwapper/PaySwap", 1000, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.TaprootSwapper/Refundwap", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.TaprootSwapper/RefundSwap", 1000, 10000, 86400),
			ratelimit.PerIPUnaryRateLimiter(redisPool, proxyAddress, "rate-limit", "/breez.TaprootSwapper/SwapParameters", 100, 1000, 86400),
			ratelimit.UnaryRateLimiter(redisPool, "rate-limit", "/breez.TaprootSwapper/SwapParameters", 1000, 10000, 86400),
		),
	)

	supportServer := support.NewServer(sendPaymentFailureNotification, breezStatus, lspFullList)
	breez.RegisterSupportServer(s, supportServer)

	swapperServer = swapper.NewServer(network, redisPool, client, ssClient, subswapClient, redeemer, ssWalletKitClient, ssRouterClient,
		insertSubswapPayment, updateSubswapPreimage, hasFilteredAddress)
	breez.RegisterSwapperServer(s, swapperServer)

	lspServer := &lsp.Server{
		DBLSPList:     lspList,
		DBLSPFullList: lspFullList,
	}

	taprootSwapperConn, err := grpc.Dial(os.Getenv("SWAPD_ADDRESS"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Fatalf("Failed to connect to swapd gRPC: %v", err)
	}
	taprootSwapperClient := breez.NewTaprootSwapperClient(taprootSwapperConn)
	taprootSwapperServer := swapd.NewServer(taprootSwapperClient)

	orchestraCustomKeys := make(map[string]string)
	if customKeysJSON := os.Getenv("ORCHESTRA_CUSTOM_API_KEYS"); customKeysJSON != "" {
		if err := json.Unmarshal([]byte(customKeysJSON), &orchestraCustomKeys); err != nil {
			log.Fatalf("Failed to parse ORCHESTRA_CUSTOM_API_KEYS: %v", err)
		}
	}

	informationServer := &server{
		chainApiServers:     chainApiServers,
		orchestraBaseURL:    os.Getenv("ORCHESTRA_BASE_URL"),
		orchestraApiKey:     os.Getenv("ORCHESTRA_API_KEY"),
		orchestraCustomKeys: orchestraCustomKeys,
	}
	breez.RegisterChannelOpenerServer(s, lspServer)
	breez.RegisterPaymentNotifierServer(s, lspServer)
	breez.RegisterInvoicerServer(s, &server{})
	breez.RegisterPosServer(s, &server{})
	breez.RegisterInformationServer(s, informationServer)
	breez.RegisterCardOrdererServer(s, &server{})
	breez.RegisterFundManagerServer(s, &server{})
	breez.RegisterCTPServer(s, &server{})
	breez.RegisterSyncNotifierServer(s, &server{})
	breez.RegisterPushTxNotifierServer(s, &server{})
	breez.RegisterInactiveNotifierServer(s, &server{})
	breez.RegisterNodeInfoServer(s, &server{})
	breez.RegisterSignerServer(s, &signer.Server{})
	breez.RegisterTaprootSwapperServer(s, taprootSwapperServer)

	// Register reflection service on gRPC server.
	reflection.Register(s)
	if err := s.Serve(lisGRPC); err != nil {
		log.Fatalf("failed to serve: %v", err)
	}
}
