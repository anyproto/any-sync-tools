package main

import (
	"context"
	"flag"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/coordinator/coordinatorproto"
	"github.com/anyproto/any-sync/net/connutil"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/net/secureservice/handshake/handshakeproto"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/net/transport/quic"
	"github.com/anyproto/any-sync/net/transport/yamux"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/go-chash"
	yamux2 "github.com/hashicorp/yamux"
	"github.com/matishsiao/goInfo"
	"go.uber.org/zap"
	"net"
	"storj.io/drpc/drpcconn"
	"strings"
	"time"
	"os"
	"gopkg.in/yaml.v3"
)

type ConfigFile struct {
	Id        string `yaml:"id"`
	NetworkId string `yaml:"networkId"`
	Nodes     []Node `yaml:"nodes"`
}

type Node struct {
	Addresses []string `yaml:"addresses"`
	PeerId    string   `yaml:"peerId"`
	Types     []string `yaml:"types"`
}

var ctx = context.Background()

var log = logger.NewNamed("netcheck")

var defaultAddrs = `
yamux://prod-any-sync-coordinator1.anyclub.org:443,
yamux://prod-any-sync-coordinator1.anyclub.org:1443,
yamux://prod-any-sync-coordinator1.toolpad.org:443,
yamux://prod-any-sync-coordinator1.toolpad.org:1443,
yamux://prod-any-sync-coordinator1.anytype.io:443,
yamux://prod-any-sync-coordinator1.anytype.io:1443,
quic://prod-any-sync-coordinator1.anyclub.org:5430
`

var (
	verbose   = flag.Bool("v", false, "verbose logs")
	addrs     = flag.String("addrs", defaultAddrs, "comma separated list of addrs")
	clientYml = flag.String("c", "", "path to client.yml file")
	nodeId    = flag.String("node", "", "peerId of a specific node from client.yml to probe (requires -c)")
)

func main() {
	flag.Parse()

	logger.SetNamedLevels(logger.LevelsFromStr("*=INFO"))
	if *verbose {
		logger.SetNamedLevels(logger.LevelsFromStr("*=DEBUG"))
	}

	if *nodeId != "" && *clientYml == "" {
		log.Fatal("the -node flag requires -c <client.yml>")
	}

	var checkAddrs []string
	if *clientYml != "" {
		file, err := os.ReadFile(*clientYml)
		if err != nil {
			log.Fatal("cannot read client.yml", zap.Error(err))
		}

		var configFile ConfigFile
		if err := yaml.Unmarshal(file, &configFile); err != nil {
			log.Fatal("cannot unmarshal client.yml", zap.Error(err))
		}

		if *nodeId != "" {
			var (
				found        bool
				availableIds []string
			)
			for _, node := range configFile.Nodes {
				availableIds = append(availableIds, node.PeerId)
				if node.PeerId != *nodeId {
					continue
				}
				found = true
				for _, address := range node.Addresses {
					checkAddrs = append(checkAddrs, normalizeAddr(address))
				}
			}
			if !found {
				log.Fatal("node not found in client.yml",
					zap.String("node", *nodeId),
					zap.Strings("availableNodes", availableIds))
			}
		} else {
			for _, node := range configFile.Nodes {
				for _, t := range node.Types {
					if t == "coordinator" {
						for _, address := range node.Addresses {
							checkAddrs = append(checkAddrs, normalizeAddr(address))
						}
					}
				}
			}
		}
	} else {
		checkAddrs = strings.Split(*addrs, ",")
	}

	info, err := goInfo.GetInfo()
	if err != nil {
		log.Warn("can't get system info", zap.Error(err))
	} else {
		info.VarDump()
	}

	a := new(app.App)
	bootstrap(a)
	if err := a.Start(ctx); err != nil {
		panic(err)
	}

	for _, addr := range checkAddrs {
		addr = strings.TrimSpace(addr)
		switch {
		case strings.HasPrefix(addr, "yamux://"):
			probeYamux(a, addr[8:])
		case strings.HasPrefix(addr, "quic://"):
			probeQuic(a, addr[7:])
		default:
			log.Warn("unexpected address scheme", zap.String("addr", addr))
		}
	}
}


// normalizeAddr prepends the yamux:// scheme to addresses that don't already
// carry an explicit scheme, matching the schemes understood by the prober.
func normalizeAddr(address string) string {
	if !strings.HasPrefix(address, "quic://") {
		address = "yamux://" + address
	}
	return address
}

func probeYamux(a *app.App, addr string) {
	ss := a.MustComponent(secureservice.CName).(secureservice.SecureService)
	l := log.With(zap.String("addr", addr))

	l.Debug("open TCP conn")
	st := time.Now()
	conn, err := net.DialTimeout("tcp", addr, time.Second*60)
	if err != nil {
		l.Warn("open TCP conn error", zap.Error(err), zap.Duration("dur", time.Since(st)))
		return
	} else {
		l.Debug("TCP conn established", zap.Duration("dur", time.Since(st)))
		l = l.With(zap.String("ip", conn.RemoteAddr().String()))
	}
	defer conn.Close()

	l.Debug("start handshake")
	hst := time.Now()
	// host is sent as SNI, same as the any-sync yamux transport does
	host, _, _ := net.SplitHostPort(addr)
	cctx, err := ss.SecureOutbound(ctx, conn, host)
	if err != nil {
		l.Warn("handshake error", zap.Error(err), zap.Duration("dur", time.Since(hst)))
		return
	} else {
		l.Debug("handshake success", zap.Duration("dur", time.Since(hst)), zap.Duration("total", time.Since(st)))
	}

	yst := time.Now()
	l.Debug("open yamux session")
	sess, err := yamux2.Client(conn, yamux2.DefaultConfig())
	if err != nil {
		l.Warn("yamux session error", zap.Error(err), zap.Duration("dur", time.Since(yst)))
		return
	} else {
		l.Debug("yamux session success", zap.Duration("dur", time.Since(yst)), zap.Duration("total", time.Since(st)))
	}

	mc := yamux.NewMultiConn(cctx, connutil.NewLastUsageConn(conn), conn.RemoteAddr().String(), sess)
	l.Debug("open sub connection")
	scst := time.Now()
	sc, err := mc.Open(ctx)
	if err != nil {
		l.Warn("open sub connection error", zap.Error(err), zap.Duration("dur", time.Since(scst)))
		return
	} else {
		l.Debug("open sub conn success", zap.Duration("dur", time.Since(scst)), zap.Duration("total", time.Since(st)))
		defer sc.Close()
	}

	l.Debug("start proto handshake")
	phst := time.Now()
	if _, err = handshake.OutgoingProtoHandshake(ctx, sc, &handshakeproto.Proto{
		Proto:     handshakeproto.ProtoType_DRPC,
		Encodings: []handshakeproto.Encoding{handshakeproto.Encoding_None},
	}); err != nil {
		l.Warn("proto handshake error", zap.Duration("dur", time.Since(phst)), zap.Error(err))
		return
	} else {
		l.Debug("proto handshake success", zap.Duration("dur", time.Since(phst)), zap.Duration("total", time.Since(st)))
	}

	l.Debug("start configuration request")
	rst := time.Now()
	resp, err := coordinatorproto.NewDRPCCoordinatorClient(drpcconn.New(sc)).NetworkConfiguration(ctx, &coordinatorproto.NetworkConfigurationRequest{})
	if err != nil {
		l.Warn("configuration request error", zap.Error(err), zap.Duration("dur", time.Since(rst)))
		return
	} else {
		l.Debug("configuration request success", zap.Duration("dur", time.Since(rst)), zap.Duration("total", time.Since(st)), zap.String("nid", resp.GetNetworkId()))
	}
	l.Info("success", zap.Duration("dur", time.Since(st)))
}

func probeQuic(a *app.App, addr string) {
	qs := a.MustComponent(quic.CName).(quic.Quic)
	l := log.With(zap.String("addr", addr))

	l.Debug("open QUIC conn")
	st := time.Now()
	mc, err := qs.Dial(ctx, addr)
	if err != nil {
		l.Warn("open QUIC conn error", zap.Error(err), zap.Duration("dur", time.Since(st)))
		return
	} else {
		l.Debug("QUIC conn established", zap.Duration("dur", time.Since(st)))
		l = l.With(zap.String("ip", mc.Addr()))
	}
	defer mc.Close()

	l.Debug("open sub connection")
	scst := time.Now()
	sc, err := mc.Open(ctx)
	if err != nil {
		l.Warn("open sub connection error", zap.Error(err), zap.Duration("dur", time.Since(scst)))
		return
	} else {
		l.Debug("open sub conn success", zap.Duration("dur", time.Since(scst)), zap.Duration("total", time.Since(st)))
		defer sc.Close()
	}

	l.Debug("start proto handshake")
	phst := time.Now()
	if _, err = handshake.OutgoingProtoHandshake(ctx, sc, &handshakeproto.Proto{
		Proto:     handshakeproto.ProtoType_DRPC,
		Encodings: []handshakeproto.Encoding{handshakeproto.Encoding_None},
	}); err != nil {
		l.Warn("proto handshake error", zap.Duration("dur", time.Since(phst)), zap.Error(err))
		return
	} else {
		l.Debug("proto handshake success", zap.Duration("dur", time.Since(phst)), zap.Duration("total", time.Since(st)))
	}

	l.Debug("start configuration request")
	rst := time.Now()
	resp, err := coordinatorproto.NewDRPCCoordinatorClient(drpcconn.New(sc)).NetworkConfiguration(ctx, &coordinatorproto.NetworkConfigurationRequest{})
	if err != nil {
		l.Warn("configuration request error", zap.Error(err), zap.Duration("dur", time.Since(rst)))
		return
	} else {
		l.Debug("configuration request success", zap.Duration("dur", time.Since(rst)), zap.Duration("total", time.Since(st)), zap.String("nid", resp.GetNetworkId()))
	}
	l.Info("success", zap.Duration("dur", time.Since(st)))
}

func bootstrap(a *app.App) {
	q := quic.New()
	a.Register(&config{}).
		Register(&nodeConf{}).
		Register(q).
		Register(&accounttest.AccountTestService{}).
		Register(secureservice.New())
	q.SetAccepter(new(accepter))
}

type config struct {
}

func (c config) Name() string          { return "config" }
func (c config) Init(a *app.App) error { return nil }

func (c config) GetYamux() yamux.Config {
	return yamux.Config{
		WriteTimeoutSec:    60,
		DialTimeoutSec:     60,
		KeepAlivePeriodSec: 120,
	}
}

func (c config) GetQuic() quic.Config {
	return quic.Config{
		WriteTimeoutSec:    60,
		DialTimeoutSec:     60,
		KeepAlivePeriodSec: 120,
	}
}

// any-sync resolves components by runtime type assertion, so check it at compile time
var _ nodeconf.Service = nodeConf{}

type nodeConf struct {
}

func (n nodeConf) Id() string {
	return "test"
}

func (n nodeConf) Configuration() nodeconf.Configuration {
	return nodeconf.Configuration{
		Id:           "test",
		NetworkId:    "",
		Nodes:        nil,
		CreationTime: time.Time{},
	}
}

func (n nodeConf) NodeIds(spaceId string) []string {
	return nil
}

func (n nodeConf) IsResponsible(spaceId string) bool {
	return false
}

func (n nodeConf) FilePeers() []string {
	return nil
}

func (n nodeConf) FileV2Peers() []string {
	return nil
}

func (n nodeConf) FileV2NodeIds(spaceId string) []string {
	return nil
}

func (n nodeConf) ObserveChanges(observer nodeconf.ChangeObserver) {}

func (n nodeConf) ConsensusPeers() []string {
	return nil
}

func (n nodeConf) CoordinatorPeers() []string {
	return nil
}

func (n nodeConf) NamingNodePeers() []string {
	return nil
}

func (n nodeConf) PaymentProcessingNodePeers() []string {
	return nil
}

func (n nodeConf) PeerAddresses(peerId string) (addrs []string, ok bool) {
	return nil, false
}

func (n nodeConf) CHash() chash.CHash {
	return nil
}

func (n nodeConf) Partition(spaceId string) (part int) {
	return 0
}

func (n nodeConf) NodeTypes(nodeId string) []nodeconf.NodeType {
	return []nodeconf.NodeType{nodeconf.NodeTypeCoordinator}
}

func (n nodeConf) NetworkCompatibilityStatus() nodeconf.NetworkCompatibilityStatus {
	return 0
}

func (n nodeConf) Init(a *app.App) (err error) {
	return nil
}

func (n nodeConf) Name() (name string) {
	return nodeconf.CName
}

func (n nodeConf) Run(ctx context.Context) (err error) {
	return nil
}

func (n nodeConf) Close(ctx context.Context) (err error) {
	return nil
}

type accepter struct {
}

func (a accepter) Accept(mc transport.MultiConn) (err error) {
	return nil
}
