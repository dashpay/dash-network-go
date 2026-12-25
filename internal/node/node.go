// Package node provides a small, typed host protocol over authenticated SSH.
// Secrets are generated/persisted on hosts; only public observations return.
package node

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dashpay/dash-network-go/internal/bootstrap"
	"github.com/dashpay/dash-network-go/internal/provision"
	"github.com/dashpay/dash-network-go/internal/transport"
	"github.com/google/go-containerregistry/pkg/name"
)

//go:embed worker.py
var recipe string

//go:embed observer.py
var observer string

func RecipeDigest() string { s := sha256.Sum256([]byte(recipe)); return hex.EncodeToString(s[:]) }

// RecipeCompatible admits the four deployment recipes before this one, for
// the networks they deployed. A deployment plan is made once: its ID is what
// the journal and every host hold, so a network stays operable only while its
// plan stays valid. The worker a host runs is always this binary's.
//
// 79f69fec… is the preceding recipe. This one renders and fingerprints a node
// exactly as it did. It differs in what it takes as unchanged: Core of a
// devnet that 5a1cbdb8… created on Platform 5.2 carries a fingerprint that
// counts `pull_policy`, and that is now read as the same configuration
// (Worker.holds). Without it such a devnet could be moved to this binary and
// would then be refused every Platform rollout. Its Platform services are
// recreated once, at the first rollout, and carry the new form from then on.
//
// 5a1cbdb8… is the recipe before that. With every dashmate release before
// Platform 5.2.0-dev.1 the later ones render a node exactly as it did (same
// config, genesis, Compose selection and service fingerprints), so no service
// of a healthy node is recreated. They differ in two things that release brought.
// A service's fingerprint leaves out when Compose may pull (`pull_policy`,
// which 5.2.0-dev.1 sets on every service and no earlier release sets): this
// tool starts every service with --pull never, so a release that only adds it
// changes no service, Core least of all. And a started chain's genesis may
// gain `app_state` when that is exactly the first protocol version its
// `app_version` already named (Worker.app_state_added): dashmate writes it
// there from 5.2.0-dev.1 on, because Tenderdash 3 no longer hands Drive the
// `app_version`. Every other change to a started genesis is refused as before.
//
// dc1a2db7… is the recipe before that: it renders alike and differs in how
// the result reaches the disk and in what it tolerates (the Platform identity
// recorded when the home holds it, files overwritten and then cut, a Core RPC
// reply without JSON, names that become paths). ec93dc9f… is the one before,
// which a live network still pins: it lacks only the existing-chain genesis
// preservation that the later recipes have.
//
// The claim is about this exact recipe: like UpgradeRecipeCompatible, the
// admission ends by itself with the next change to it.
func RecipeCompatible(digest string) bool {
	return digest == RecipeDigest() || slices.Contains(AcceptedRecipes(), digest)
}

// AcceptedRecipes lists the earlier deployment recipes RecipeCompatible admits.
// `dashnet recipes` prints them.
func AcceptedRecipes() []string {
	if RecipeDigest() != "771c32b4e777ef525d0e6effbdc5aa1ce648f1e8cc2b027f8d378f9b6e749f79" {
		return nil
	}
	return []string{
		"79f69fec33bfe3908997cd6352caddc10e28475f8522e9115e511a88c9d76a01",
		"5a1cbdb8e33f2b0e246b520b778ea141d15557ec0eecdc2d2c845f552d31160b",
		"dc1a2db706bf16f1889af77016c3f8169056f60a3481bef4a0eeae2223351ce4",
		"ec93dc9fb2e5a105eed96de54aedf2336488839501a2545fba3090c6ad1190e2",
	}
}

func ObservationDigest() string {
	s := sha256.Sum256([]byte(observer))
	return hex.EncodeToString(s[:])
}

func workerScript(action string) string {
	if miningAction(action) {
		return "__name__ = 'dashnet_mining'\n" + recipe + "\n" + observer + "\n" + miningRecipe + "\nmain()\n"
	}
	if action == "join-start" || action == "join-status" {
		return "__name__ = 'dashnet_join'\n" + recipe + "\n" + joinRecipe + "\nmain()\n"
	}
	if action == "upgrade-stage" || action == "upgrade-apply" {
		return "__name__ = 'dashnet_upgrade'\n" + recipe + "\n" + observer + "\n" + upgradeRecipe + "\nmain()\n"
	}
	if action == "inspect" || action == "core-status" || action == "platform-status" {
		// Do not execute the original entry point until the observation-only
		// capability guard and compatible RPC reader have been installed.
		return "__name__ = 'dashnet_observation'\n" + recipe + "\n" + observer + "\nmain()\n"
	}
	return recipe
}

type Target struct {
	Name         string `json:"name"`
	Role         string `json:"role"`
	Architecture string `json:"architecture"`
	InstanceID   string `json:"instanceId"`
	SSHAddress   string `json:"sshAddress"`
	PeerAddress  string `json:"peerAddress"`
	// PrivateAddress is the VPC address when PeerAddress is a public Elastic
	// IP (which is not bound to the instance's interface). Omitted in older plans.
	PrivateAddress string            `json:"privateAddress,omitempty"`
	Images         []bootstrap.Image `json:"images"`
}

var resourceID = regexp.MustCompile(`^i-([0-9a-f]{8}|[0-9a-f]{17})$`)
var nodeName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,66}$`)

func (t Target) Validate() error {
	if !nodeName.MatchString(t.Name) || !resourceID.MatchString(t.InstanceID) {
		return errors.New("invalid node name or instance ID")
	}
	addresses := []string{t.SSHAddress, t.PeerAddress}
	if t.PrivateAddress != "" {
		addresses = append(addresses, t.PrivateAddress)
	}
	for _, s := range addresses {
		ip := net.ParseIP(s)
		if ip == nil || ip.To4() == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
			return errors.New("node requires usable IPv4 addresses")
		}
	}
	return nil
}

type Ports struct {
	CoreP2P     int `json:"coreP2P"`
	CoreRPC     int `json:"coreRPC"`
	CoreZMQ     int `json:"coreZMQ"`
	PlatformP2P int `json:"platformP2P"`
	PlatformRPC int `json:"platformRPC"`
	DriveABCI   int `json:"driveABCI"`
	DriveGRPC   int `json:"driveGRPC"`
	DAPIGRPC    int `json:"dapiGRPC"`
	DAPIJSON    int `json:"dapiJSON"`
	Gateway     int `json:"gateway"`
}

var DefaultPorts = Ports{20001, 20002, 29998, 26656, 26657, 26658, 26670, 3010, 3009, 1443}

type Context struct {
	PlanID                 string `json:"planId"`
	ComputePlanID          string `json:"computePlanId"`
	BootstrapID            string `json:"bootstrapId"`
	Network                string `json:"network"`
	CoreNetwork            string `json:"coreNetwork"`
	PlatformChainID        string `json:"platformChainId"`
	GenesisTime            string `json:"genesisTime"`
	InitialProtocolVersion uint32 `json:"initialProtocolVersion"`
	MiningIntervalSeconds  int    `json:"miningIntervalSeconds"`
	MiningNodeName         string `json:"miningNodeName"`
	PremineHeight          int    `json:"premineHeight,omitempty"`
	// PlatformEpochSeconds is Drive's epoch length; 0 (older plans) runs 3600.
	PlatformEpochSeconds int `json:"platformEpochSeconds,omitempty"`
	// Advertise is "public" when nodes register and advertise their public
	// Elastic IPs; empty means private VPC addresses (older plans).
	Advertise string `json:"advertise,omitempty"`
	// GatewayTLS is set when validators serve publicly trusted certificates.
	GatewayTLS *GatewayTLS `json:"gatewayTls,omitempty"`
	CorePeers  []string    `json:"corePeers"`
	Ports      Ports       `json:"ports"`
	// SidecarImages pins, for this node's architecture, the images its
	// release's dashmate selects for Tor and the gateway rate limiter.
	SidecarImages map[string]string `json:"sidecarImages,omitempty"`
}

// GatewayTLS makes each validator's gateway serve a publicly trusted ACME
// certificate for its public IP. The ACME client image is pinned per
// architecture; certificates renew in place and Envoy reloads them.
type GatewayTLS struct {
	Issuer string            `json:"issuer"`
	Email  string            `json:"email"`
	Images map[string]string `json:"images"`
}

var acmeEmail = regexp.MustCompile(`^[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9.-]{1,190}\.[A-Za-z]{2,24}$`)

// ACMEIssuers maps supported issuers to their ACME directories.
var ACMEIssuers = map[string]string{
	"letsencrypt":         "https://acme-v02.api.letsencrypt.org/directory",
	"letsencrypt-staging": "https://acme-staging-v02.api.letsencrypt.org/directory",
}

func (g GatewayTLS) Validate(architectures []string) error {
	if _, ok := ACMEIssuers[g.Issuer]; !ok || !acmeEmail.MatchString(g.Email) {
		return errors.New("gateway TLS needs a supported issuer and a contact email")
	}
	if len(g.Images) != len(architectures) {
		return errors.New("gateway TLS needs one pinned ACME client image per validator architecture")
	}
	for _, arch := range architectures {
		ref, err := name.NewDigest(g.Images[arch], name.StrictValidation)
		if err != nil || !strings.HasPrefix(ref.DigestStr(), "sha256:") {
			return errors.New("gateway TLS ACME client images must be pinned by sha256")
		}
	}
	return nil
}

type Peer struct {
	Name              string `json:"name"`
	Address           string `json:"address"`
	NodeID            string `json:"nodeId"`
	OperatorPublicKey string `json:"operatorPublicKey"`
	ProTxHash         string `json:"proTxHash,omitempty"`
}
type Request struct {
	MiningControl         *MiningControl `json:"miningControl,omitempty"`
	Join                  *CoreJoin      `json:"join,omitempty"`
	Context               Context        `json:"context"`
	Target                Target         `json:"target"`
	Action                string         `json:"action"`
	SporkAddress          string         `json:"sporkAddress,omitempty"`
	PayoutAddress         string         `json:"payoutAddress,omitempty"`
	Registration          *Peer          `json:"registration,omitempty"`
	Peers                 []Peer         `json:"peers,omitempty"`
	GenesisCoreHeight     int64          `json:"genesisCoreHeight,omitempty"`
	RequiredBalance       int64          `json:"requiredBalance,omitempty"`
	RequiredConfirmations int            `json:"requiredConfirmations,omitempty"`
	ReferenceHeight       int64          `json:"referenceHeight,omitempty"`
	Upgrade               *ImageChange   `json:"upgrade,omitempty"`
	// Transient input candidates. They are never journaled or printed, and the
	// worker refuses to replace existing identity files on resume.
	NodePrivateKey string `json:"nodePrivateKey,omitempty"`
	TLSCertificate string `json:"tlsCertificate,omitempty"`
	TLSPrivateKey  string `json:"tlsPrivateKey,omitempty"`
}
type Mining struct {
	Running     bool   `json:"running"`
	ContainerID string `json:"containerId"`
	Restarts    int    `json:"restarts"`
}
type Core struct {
	CheckpointHash  string         `json:"checkpointHash,omitempty"`
	StartedAt       string         `json:"startedAt,omitempty"`
	Mining          *Mining        `json:"mining,omitempty"`
	Genesis         string         `json:"genesis"`
	Height          int64          `json:"height"`
	Headers         int64          `json:"headers"`
	Synced          bool           `json:"synced"`
	IBD             bool           `json:"ibd"`
	Peers           int            `json:"peers"`
	ContainerID     string         `json:"containerId"`
	Restarts        int            `json:"restarts"`
	ConfigSHA256    string         `json:"configSha256"`
	MasternodeState string         `json:"masternodeState,omitempty"`
	ProTxHash       string         `json:"proTxHash,omitempty"`
	ChainLockHeight int64          `json:"chainLockHeight"`
	Quorums         map[string]int `json:"quorums"`
}
type Platform struct {
	Protocol   uint32   `json:"protocol,omitempty"`
	Validators []string `json:"validators,omitempty"`
	Height     int64    `json:"height"`
	// BlockAge is the seconds since the latest Platform block, by the node's clock.
	BlockAge           int64             `json:"blockAge"`
	DAPIHeight         int64             `json:"dapiHeight"`
	CatchingUp         bool              `json:"catchingUp"`
	ChainID            string            `json:"chainId"`
	NodeID             string            `json:"nodeId"`
	ProTxHash          string            `json:"proTxHash"`
	DriveVersion       string            `json:"driveVersion"`
	ReferenceBlockHash string            `json:"referenceBlockHash,omitempty"`
	Containers         map[string]string `json:"containers"`
	Restarts           map[string]int    `json:"restarts"`
}

// Render describes a node's dashmate render: the release that rendered it,
// the sidecar images that release requests, and (staging an upgrade) the
// services it changes, or the Core services whose changes wait for a Core
// rollout.
type Render struct {
	Version  string            `json:"version"`
	Sidecars map[string]string `json:"sidecars"`
	Changes  []string          `json:"changes,omitempty"`
	Deferred []string          `json:"deferred,omitempty"`
}

var dashmateVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[a-z0-9.]+)?$`)

func (r *Render) validate() error {
	if r == nil {
		return nil
	}
	if !dashmateVersion.MatchString(r.Version) || len(r.Sidecars) > len(provision.SidecarServices) {
		return errors.New("invalid dashmate render observation")
	}
	for service, ref := range r.Sidecars {
		if !slices.Contains(provision.SidecarServices, service) {
			return errors.New("render requests an unsupported sidecar service")
		}
		if _, err := provision.Reference(ref); err != nil {
			return errors.New("render requests an invalid sidecar image")
		}
	}
	for _, list := range [][]string{r.Changes, r.Deferred} {
		for _, service := range list {
			if !slices.Contains(provision.PlatformServices, service) && service != "core" && service != "core_tor" {
				return errors.New("render reports an unknown service")
			}
		}
	}
	return nil
}

type Observation struct {
	MiningPause       *MiningPause `json:"miningPause,omitempty"`
	InstanceID        string       `json:"instanceId"`
	PlanID            string       `json:"planId"`
	Action            string       `json:"action"`
	Error             string       `json:"error,omitempty"`
	Core              *Core        `json:"core,omitempty"`
	Platform          *Platform    `json:"platform,omitempty"`
	OperatorPublicKey string       `json:"operatorPublicKey,omitempty"`
	PlatformNodeID    string       `json:"platformNodeId,omitempty"`
	PayoutAddress     string       `json:"payoutAddress,omitempty"`
	SporkAddress      string       `json:"sporkAddress,omitempty"`
	ProTxHash         string       `json:"proTxHash,omitempty"`
	Confirmations     int          `json:"confirmations,omitempty"`
	Balance           int64        `json:"balance,omitempty"`
	Render            *Render      `json:"render,omitempty"`
}
type Backend interface {
	Call(context.Context, Request) (Observation, error)
}
type Remote struct {
	SSH             bootstrap.Remote
	Access          bootstrap.Access
	Account, Region string
}

var actions = map[string]bool{"inspect": true, "render": true, "core-start": true, "core-status": true, "identity": true, "wallet": true, "core-finalize": true, "fund": true, "register": true, "activate": true, "fast-forward": true, "mine-start": true, "mine-pause": true, "platform-start": true, "platform-status": true, "stop": true}
var diagnostic = regexp.MustCompile(`^[a-z0-9:_-]{1,120}$`)

// Refusal is a host worker's own sanitized account of why it stopped. Every
// worker prints "<stage>:<reason>" (main in worker.py): the stage says how far
// it had come, the reason is the code a caller may act on. Callers match the
// reason, never the text: the stage differs with the action and the worker.
type Refusal struct {
	Stage, Reason string
	code          string
	cause         error
}

func (e *Refusal) Error() string { return fmt.Sprintf("node %s: %v", e.code, e.cause) }
func (e *Refusal) Unwrap() error { return e.cause }

// Only Call makes one, from what a worker printed: tests in other packages
// take theirs from testdata/refusals.json through Call, not from memory.
func refused(code string, cause error) error {
	e := &Refusal{Reason: code, code: code, cause: cause}
	if stage, reason, found := strings.Cut(code, ":"); found {
		e.Stage, e.Reason = stage, reason
	}
	return e
}

// RefusalReason is the reason of the worker refusal in err, or "".
func RefusalReason(err error) string {
	var e *Refusal
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

func (r Remote) Call(ctx context.Context, q Request) (Observation, error) {
	if r.SSH == nil {
		return Observation{}, errors.New("authenticated SSH required")
	}
	if _, ok := ctx.Deadline(); !ok {
		return Observation{}, errors.New("node operation requires a deadline")
	}
	if miningAction(q.Action) {
		if err := q.validateMining(); err != nil {
			return Observation{}, err
		}
	} else if q.Action == "join-start" || q.Action == "join-status" {
		if err := q.validateJoin(); err != nil {
			return Observation{}, err
		}
	} else if !actions[q.Action] {
		if q.Action != "upgrade-stage" && q.Action != "upgrade-apply" {
			return Observation{}, errors.New("unsupported node action")
		}
		if err := q.validateUpgrade(); err != nil {
			return Observation{}, err
		}
	}
	if err := q.Target.Validate(); err != nil {
		return Observation{}, err
	}
	if q.Action == "identity" {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return Observation{}, err
		}
		q.NodePrivateKey = base64.StdEncoding.EncodeToString(priv)
		cert, key, err := certificate(q.Target)
		if err != nil {
			return Observation{}, err
		}
		q.TLSCertificate = cert
		q.TLSPrivateKey = key
	}
	body, err := json.Marshal(q)
	if err != nil {
		return Observation{}, err
	}
	var compressed bytes.Buffer
	z := zlib.NewWriter(&compressed)
	_, _ = z.Write([]byte(workerScript(q.Action)))
	_ = z.Close()
	command := "/usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/root /usr/bin/python3 -c \"import base64,zlib;exec(zlib.decompress(base64.b64decode('" + base64.StdEncoding.EncodeToString(compressed.Bytes()) + "')))\""
	if r.Access.User != "root" {
		command = "sudo -n -- " + command
	}
	endpoint := transport.Endpoint{Address: q.Target.SSHAddress, Port: r.Access.Port, HostAlias: fmt.Sprintf("%s.%s.%s.dashnet", q.Target.InstanceID, r.Region, r.Account)}
	data, runErr := r.SSH.Run(ctx, endpoint, command, string(body))
	var o Observation
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	decodeErr := d.Decode(&o)
	var extra any
	if decodeErr == nil && !errors.Is(d.Decode(&extra), io.EOF) {
		decodeErr = errors.New("extra node output")
	}
	if runErr != nil {
		if decodeErr == nil && diagnostic.MatchString(o.Error) {
			return Observation{}, refused(o.Error, runErr)
		}
		return Observation{}, runErr
	}
	if decodeErr != nil || o.Error != "" || o.InstanceID != q.Target.InstanceID || o.PlanID != q.Context.PlanID || o.Action != q.Action || o.Render.validate() != nil {
		return Observation{}, errors.New("invalid/mismatched node observation; raw output withheld")
	}
	return o, nil
}
func certificate(t Target) (string, string, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", err
	}
	c := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: t.Name}, DNSNames: []string{t.Name, "localhost"}, IPAddresses: []net.IP{net.ParseIP(t.PeerAddress), net.ParseIP(t.SSHAddress), net.ParseIP("127.0.0.1")}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, c, c, pub, key)
	if err != nil {
		return "", "", err
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})), nil
}
func SafeError(err error) string {
	if err == nil {
		return ""
	}
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	if len(s) > 4096 {
		s = s[:4096]
	}
	return s
}
