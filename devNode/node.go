package devNode

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/accounts/external"
	"github.com/ethereum/go-ethereum/accounts/keystore"
	"github.com/ethereum/go-ethereum/accounts/scwallet"
	"github.com/ethereum/go-ethereum/accounts/usbwallet"
	"github.com/ethereum/go-ethereum/cmd/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/catalyst"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/urfave/cli/v2"
)

var (
	// starting port for HTTP and WS to avoid node init conflicts
	startHttpPort = 20000
	nodeFactory   *DevNodeFactory
)

// DevNodeFactory is a factory for creating dev nodes for testing.
type DevNodeFactory struct {
	nodes []*DevNode
}

// GetDevNodeFactory returns the singleton instance of DevNodeFactory.
func GetDevNodeFactory() *DevNodeFactory {
	if nodeFactory == nil {
		nodeFactory = &DevNodeFactory{}
	}
	return nodeFactory
}

// DevNode represents a development Ethereum node for testing.
type DevNode struct {
	chainId   *big.Int
	node      *node.Node
	rpcClient *rpc.Client
	httpPort  int
	wsPort    int
}

// Close shuts down the dev node.
func (dn *DevNode) Close() {
	dn.rpcClient.Close()
	dn.node.Close()
}

// GetDeveloperKey returns the developer private key.
func (dn *DevNode) GetDeveloperKey() *ecdsa.PrivateKey {
	return utils.DeveloperKey
}

// GetDeveloperAddress returns the developer account address.
func (dn *DevNode) GetDeveloperAddress() common.Address {
	return utils.DeveloperAddr
}

// GetChainID returns the chain ID of the dev node.
func (dn *DevNode) GetChainID() *big.Int {
	return dn.chainId
}

// GetHTTPPort returns the HTTP port of the dev node.
func (dn *DevNode) GetHTTPPort() int {
	return dn.httpPort
}

// GetWSPort returns the WS port of the dev node.
func (dn *DevNode) GetWSPort() int {
	return dn.wsPort
}

// GetRPCClient returns the RPC client of the dev node.
func (dn *DevNode) GetRPCClient() *rpc.Client {
	return dn.rpcClient
}

// gethConfig represents the configuration for the Geth node.
type gethConfig struct {
	Eth      ethconfig.Config
	Node     node.Config
	Ethstats struct{ URL string }
	Metrics  metrics.Config
}

type Option func(*DevNode) error

// NewNode creates and starts a new dev node for testing.
func (dnf *DevNodeFactory) NewNode(t *testing.T, chainId *big.Int, options ...Option) *DevNode {
	var node *DevNode
	app := &cli.App{
		Flags: slices.Concat(
			nodeFlags,
			rpcFlags,
			consoleFlags,
			metricsFlags,
		),
		Action: func(ctx *cli.Context) error {
			node = &DevNode{
				chainId:  chainId,
				httpPort: startHttpPort + (len(dnf.nodes) * 2),
				wsPort:   startHttpPort + (len(dnf.nodes) * 2) + 1,
			}
			dnf.nodes = append(dnf.nodes, node)
			node.Start(t, ctx, options...)
			return nil
		},
	}

	orig := os.Args
	defer func() { os.Args = orig }()

	os.Args = []string{"gethDevInstance", "--dev"}
	if err := app.Run(os.Args); err != nil {
		t.Fatalf("failed to run app: %v", err)
	}
	return node
}

// Start starts the dev node.
func (dn *DevNode) Start(t *testing.T, ctx *cli.Context, options ...Option) {
	var cfg *gethConfig
	if dn.httpPort != 0 && dn.wsPort != 0 {
		cfg = getGETHConfig(dn.httpPort, dn.wsPort)
	} else {
		cfg = getDefaultGethConfig()
	}

	utils.SetNodeConfig(ctx, &cfg.Node)

	// Create node stack
	stack, err := node.New(&cfg.Node)
	if err != nil {
		t.Fatalf("Failed to create the node stack: %v", err)
	}
	dn.node = stack

	// Node doesn't by default populate account manager backends
	if err := setAccountManagerBackends(dn.node.Config(), dn.node.AccountManager(), dn.node.KeyStoreDir()); err != nil {
		t.Fatalf("failed to set account manager backends: %v", err)
	}

	utils.SetEthConfig(ctx, dn.node, &cfg.Eth)
	cfg.Eth.Genesis.Config.ChainID = dn.chainId

	backend, ethSvc := utils.RegisterEthService(dn.node, &cfg.Eth)

	// Register log filter RPC API.
	utils.RegisterFilterAPI(dn.node, backend, &cfg.Eth)

	// Start dev mode.
	simBeacon, err := catalyst.NewSimulatedBeacon(ctx.Uint64(utils.DeveloperPeriodFlag.Name), cfg.Eth.Miner.PendingFeeRecipient, ethSvc)
	if err != nil {
		t.Fatalf("failed to register dev mode catalyst service: %v", err)
	}
	catalyst.RegisterSimulatedBeaconAPIs(dn.node, simBeacon)
	dn.node.RegisterLifecycle(simBeacon)

	// Start the node
	t.Logf("Starting Dev node  (RPC: http://127.0.0.1:%d | WS: ws://127.0.0.1:%d | ChainID: %s)", dn.httpPort, dn.wsPort, dn.chainId.String())
	utils.StartNode(ctx, dn.node, false)

	// Attach in-process RPC
	dn.rpcClient = dn.node.Attach()

	const timeout = 30 * time.Second
	start := time.Now()

	// wait for the node to be ready to serve requests
	const maxDelay = 100 * time.Millisecond
	delay := time.Millisecond
	for time.Since(start) < timeout {
		chainId, err := ethclient.NewClient(dn.rpcClient).ChainID(context.Background())
		if err != nil {
			time.Sleep(delay)
			delay = 2 * delay
			if delay > maxDelay {
				delay = maxDelay
			}
			continue
		}
		t.Logf("Node with chain id is %s ready to accept requests", chainId.String())
		break
	}

	// apply additional options
	for _, opt := range options {
		err := opt(dn)
		if err != nil {
			t.Fatalf("Unable to apply node options: %v", err)
		}
	}
}

// GetDevAuth returns a TransactOpts for the developer account.
func (dn *DevNode) GetDevAuth() (*bind.TransactOpts, error) {

	auth, err := bind.NewKeyedTransactorWithChainID(
		dn.GetDeveloperKey(),
		dn.GetChainID(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create auth transactor: %v", err)
	}
	return auth, nil
}

// WaitForReceipt waits for the transaction receipt for the given transaction hash.
func (dn *DevNode) WaitForReceipt(txHash common.Hash) error {
	sleepTime := time.Millisecond
	const maxSleep = 100 * time.Millisecond

	client := ethclient.NewClient(dn.rpcClient)
	for {
		select {
		case <-time.After(10 * time.Second):
			return fmt.Errorf("timeout waiting for transaction receipt: %s", txHash.String())
		default:
			receipt, err := client.TransactionReceipt(context.Background(), txHash)
			if err == nil && receipt != nil {
				return nil
			}
			time.Sleep(sleepTime)
			sleepTime = sleepTime * 2
			if sleepTime > maxSleep {
				sleepTime = maxSleep
			}
		}
	}
}

// setAccountManagerBackends sets up the account manager backends based on the node configuration.
func setAccountManagerBackends(conf *node.Config, am *accounts.Manager, keydir string) error {
	scryptN := keystore.StandardScryptN
	scryptP := keystore.StandardScryptP
	if conf.UseLightweightKDF {
		scryptN = keystore.LightScryptN
		scryptP = keystore.LightScryptP
	}

	// Assemble the supported backends
	if len(conf.ExternalSigner) > 0 {
		log.Info("Using external signer", "url", conf.ExternalSigner)
		if extBackend, err := external.NewExternalBackend(conf.ExternalSigner); err == nil {
			am.AddBackend(extBackend)
			return nil
		} else {
			return fmt.Errorf("error connecting to external signer: %v", err)
		}
	}

	am.AddBackend(keystore.NewKeyStore(keydir, scryptN, scryptP))
	if conf.USB {
		// Start a USB hub for Ledger hardware wallets
		if ledgerhub, err := usbwallet.NewLedgerHub(); err != nil {
			log.Warn(fmt.Sprintf("Failed to start Ledger hub, disabling: %v", err))
		} else {
			am.AddBackend(ledgerhub)
		}
		// Start a USB hub for Trezor hardware wallets (HID version)
		if trezorhub, err := usbwallet.NewTrezorHubWithHID(); err != nil {
			log.Warn(fmt.Sprintf("Failed to start HID Trezor hub, disabling: %v", err))
		} else {
			am.AddBackend(trezorhub)
		}
		// Start a USB hub for Trezor hardware wallets (WebUSB version)
		if trezorhub, err := usbwallet.NewTrezorHubWithWebUSB(); err != nil {
			log.Warn(fmt.Sprintf("Failed to start WebUSB Trezor hub, disabling: %v", err))
		} else {
			am.AddBackend(trezorhub)
		}
	}
	if len(conf.SmartCardDaemonPath) > 0 {
		// Start a smart card hub
		if schub, err := scwallet.NewHub(conf.SmartCardDaemonPath, scwallet.Scheme, keydir); err != nil {
			log.Warn(fmt.Sprintf("Failed to start smart card hub, disabling: %v", err))
		} else {
			am.AddBackend(schub)
		}
	}

	return nil
}

// getDefaultGethConfig returns a gethConfig with the default HTTP and WS ports.
func getDefaultGethConfig() *gethConfig {
	return getGETHConfig(8545, 8546)
}

// getGETHConfig returns a gethConfig with the specified HTTP and WS ports.
func getGETHConfig(httpPort int, wsPort int) *gethConfig {

	// Node configuration
	nodeConfig := node.Config{
		HTTPHost: "127.0.0.1",
		HTTPPort: httpPort,
		WSHost:   "127.0.0.1",
		WSPort:   wsPort,
	}

	return &gethConfig{
		Eth:     ethconfig.Defaults,
		Node:    nodeConfig,
		Metrics: metrics.DefaultConfig,
	}
}

// WithAccount funds the given account with the specified amount and sets it as the sender for the node.
func WithAccount(ctx context.Context, accountAddr common.Address, amount *big.Int) Option {
	return func(node *DevNode) error {
		client := ethclient.NewClient(node.rpcClient)

		nonce, err := client.PendingNonceAt(ctx, node.GetDeveloperAddress())
		if err != nil {
			return fmt.Errorf("failed to get nonce: %w", err)
		}

		price, err := client.SuggestGasPrice(ctx)
		if err != nil {
			return fmt.Errorf("failed to get gas price: %w", err)
		}

		tx, err := types.SignTx(
			types.NewTx(
				&types.AccessListTx{
					ChainID:  node.GetChainID(),
					Gas:      21000,
					GasPrice: price,
					To:       &accountAddr,
					Value:    amount,
					Nonce:    nonce,
				}),
			types.NewLondonSigner(node.GetChainID()),
			node.GetDeveloperKey(),
		)
		if err != nil {
			return fmt.Errorf("failed to sign transaction: %w", err)
		}
		err = client.SendTransaction(ctx, tx)
		if err != nil {
			return fmt.Errorf("failed to send transaction: %w", err)
		}
		err = node.WaitForReceipt(tx.Hash())
		if err != nil {
			return fmt.Errorf("failed to wait for receipt: %w", err)
		}
		return nil
	}
}

var (
	// flags that configure the node
	nodeFlags = slices.Concat([]cli.Flag{
		utils.IdentityFlag,
		utils.UnlockedAccountFlag,
		utils.PasswordFileFlag,
		utils.BootnodesFlag,
		utils.MinFreeDiskSpaceFlag,
		utils.KeyStoreDirFlag,
		utils.ExternalSignerFlag,
		utils.NoUSBFlag, // deprecated
		utils.USBFlag,
		utils.SmartCardDaemonPathFlag,
		utils.OverrideOsaka,
		utils.OverrideBPO1,
		utils.OverrideBPO2,
		utils.OverrideVerkle,
		utils.EnablePersonal, // deprecated
		utils.TxPoolLocalsFlag,
		utils.TxPoolNoLocalsFlag,
		utils.TxPoolJournalFlag,
		utils.TxPoolRejournalFlag,
		utils.TxPoolPriceLimitFlag,
		utils.TxPoolPriceBumpFlag,
		utils.TxPoolAccountSlotsFlag,
		utils.TxPoolGlobalSlotsFlag,
		utils.TxPoolAccountQueueFlag,
		utils.TxPoolGlobalQueueFlag,
		utils.TxPoolLifetimeFlag,
		utils.BlobPoolDataDirFlag,
		utils.BlobPoolDataCapFlag,
		utils.BlobPoolPriceBumpFlag,
		utils.SyncModeFlag,
		utils.SyncTargetFlag,
		utils.ExitWhenSyncedFlag,
		utils.GCModeFlag,
		utils.SnapshotFlag,
		utils.TxLookupLimitFlag, // deprecated
		utils.TransactionHistoryFlag,
		utils.ChainHistoryFlag,
		utils.LogHistoryFlag,
		utils.LogNoHistoryFlag,
		utils.LogExportCheckpointsFlag,
		utils.StateHistoryFlag,
		utils.LightKDFFlag,
		utils.EthRequiredBlocksFlag,
		utils.LegacyWhitelistFlag, // deprecated
		utils.CacheFlag,
		utils.CacheDatabaseFlag,
		utils.CacheTrieFlag,
		utils.CacheTrieJournalFlag,   // deprecated
		utils.CacheTrieRejournalFlag, // deprecated
		utils.CacheGCFlag,
		utils.CacheSnapshotFlag,
		utils.CacheNoPrefetchFlag,
		utils.CachePreimagesFlag,
		utils.CacheLogSizeFlag,
		utils.FDLimitFlag,
		utils.CryptoKZGFlag,
		utils.ListenPortFlag,
		utils.DiscoveryPortFlag,
		utils.MaxPeersFlag,
		utils.MaxPendingPeersFlag,
		utils.MiningEnabledFlag, // deprecated
		utils.MinerGasLimitFlag,
		utils.MinerGasPriceFlag,
		utils.MinerEtherbaseFlag, // deprecated
		utils.MinerExtraDataFlag,
		utils.MinerRecommitIntervalFlag,
		utils.MinerPendingFeeRecipientFlag,
		utils.MinerNewPayloadTimeoutFlag, // deprecated
		utils.NATFlag,
		utils.NoDiscoverFlag,
		utils.DiscoveryV4Flag,
		utils.DiscoveryV5Flag,
		utils.LegacyDiscoveryV5Flag, // deprecated
		utils.NetrestrictFlag,
		utils.NodeKeyFileFlag,
		utils.NodeKeyHexFlag,
		utils.DNSDiscoveryFlag,
		utils.DeveloperFlag,
		utils.DeveloperGasLimitFlag,
		utils.DeveloperPeriodFlag,
		utils.VMEnableDebugFlag,
		utils.VMTraceFlag,
		utils.VMTraceJsonConfigFlag,
		utils.VMWitnessStatsFlag,
		utils.VMStatelessSelfValidationFlag,
		utils.NetworkIdFlag,
		utils.EthStatsURLFlag,
		utils.GpoBlocksFlag,
		utils.GpoPercentileFlag,
		utils.GpoMaxGasPriceFlag,
		utils.GpoIgnoreGasPriceFlag,
		utils.LogDebugFlag,
		utils.LogBacktraceAtFlag,
		utils.BeaconApiFlag,
		utils.BeaconApiHeaderFlag,
		utils.BeaconThresholdFlag,
		utils.BeaconNoFilterFlag,
		utils.BeaconConfigFlag,
		utils.BeaconGenesisRootFlag,
		utils.BeaconGenesisTimeFlag,
		utils.BeaconCheckpointFlag,
		utils.BeaconCheckpointFileFlag,
	}, utils.NetworkFlags, utils.DatabaseFlags)

	rpcFlags = []cli.Flag{
		utils.HTTPEnabledFlag,
		utils.HTTPListenAddrFlag,
		utils.HTTPPortFlag,
		utils.HTTPCORSDomainFlag,
		utils.AuthListenFlag,
		utils.AuthPortFlag,
		utils.AuthVirtualHostsFlag,
		utils.JWTSecretFlag,
		utils.HTTPVirtualHostsFlag,
		utils.GraphQLEnabledFlag,
		utils.GraphQLCORSDomainFlag,
		utils.GraphQLVirtualHostsFlag,
		utils.HTTPApiFlag,
		utils.HTTPPathPrefixFlag,
		utils.WSEnabledFlag,
		utils.WSListenAddrFlag,
		utils.WSPortFlag,
		utils.WSApiFlag,
		utils.WSAllowedOriginsFlag,
		utils.WSPathPrefixFlag,
		utils.IPCDisabledFlag,
		utils.IPCPathFlag,
		utils.InsecureUnlockAllowedFlag,
		utils.RPCGlobalGasCapFlag,
		utils.RPCGlobalEVMTimeoutFlag,
		utils.RPCGlobalTxFeeCapFlag,
		utils.RPCGlobalLogQueryLimit,
		utils.AllowUnprotectedTxs,
		utils.BatchRequestLimit,
		utils.BatchResponseMaxSize,
	}

	metricsFlags = []cli.Flag{
		utils.MetricsEnabledFlag,
		utils.MetricsEnabledExpensiveFlag,
		utils.MetricsHTTPFlag,
		utils.MetricsPortFlag,
		utils.MetricsEnableInfluxDBFlag,
		utils.MetricsInfluxDBEndpointFlag,
		utils.MetricsInfluxDBDatabaseFlag,
		utils.MetricsInfluxDBUsernameFlag,
		utils.MetricsInfluxDBPasswordFlag,
		utils.MetricsInfluxDBTagsFlag,
		utils.MetricsEnableInfluxDBV2Flag,
		utils.MetricsInfluxDBTokenFlag,
		utils.MetricsInfluxDBBucketFlag,
		utils.MetricsInfluxDBOrganizationFlag,
		utils.StateSizeTrackingFlag,
	}
	consoleFlags = []cli.Flag{
		utils.JSpathFlag,
		utils.ExecFlag,
		utils.PreloadJSFlag,
	}
)
