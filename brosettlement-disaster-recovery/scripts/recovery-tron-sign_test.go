package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coretss "github.com/BroLabel/brosettlement-mpc-core/tss"
	"github.com/btcsuite/btcd/btcec/v2"
)

func TestDiscoverWalletBySourceAddress(t *testing.T) {
	privateKey, publicKey := btcec.PrivKeyFromBytes(bytes.Repeat([]byte{0x21}, 32))
	defer privateKey.Zero()
	accountPublic := publicKey.SerializeUncompressed()
	chainCode := bytes.Repeat([]byte{0x42}, 32)
	network := networkConfig{name: "nile", chain: nileChain}
	targetIndex := 7
	targetContext := coretss.DerivationContext{
		ProfileID:       "test",
		Chain:           nileChain,
		Algorithm:       coretss.AlgorithmECDSA,
		Curve:           coretss.CurveSecp256k1,
		Scheme:          coretss.DerivationSchemeBIP32Secp256k1,
		PublicKeyFormat: coretss.PublicKeyFormatUncompressedHex,
		AccountPath:     tronAccountPath,
		ChildPath:       fmt.Sprintf("/0/%d", targetIndex),
		FullPath:        fmt.Sprintf("%s/0/%d", tronAccountPath, targetIndex),
		AddressEncoding: "tron_base58check",
	}
	targetPublic, err := coretss.DeriveECDSAChildPublicKey(hex.EncodeToString(accountPublic), chainCode, targetContext)
	if err != nil {
		t.Fatal(err)
	}
	targetAddress, err := tronAddressFromPublicKey(targetPublic)
	if err != nil {
		t.Fatal(err)
	}

	gotContext, gotPublic, gotAddress, gotIndex, err := discoverWallet(accountPublic, chainCode, targetAddress, targetIndex+1, network)
	if err != nil {
		t.Fatal(err)
	}
	if gotIndex != targetIndex || gotAddress != targetAddress || gotPublic != targetPublic || gotContext.ChildPath != "/0/7" || gotContext.FullPath != "m/44'/195'/0'/0/7" {
		t.Fatalf("unexpected discovery result: index=%d address=%s child=%s full=%s", gotIndex, gotAddress, gotContext.ChildPath, gotContext.FullPath)
	}
	if _, _, _, _, err := discoverWallet(accountPublic, chainCode, targetAddress, targetIndex, network); err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("expected bounded not-found error, got %v", err)
	}
}

func TestParseDecimalAmount(t *testing.T) {
	tests := []struct {
		raw      string
		decimals int
		want     string
		wantErr  bool
	}{
		{raw: "1", decimals: 6, want: "1000000"},
		{raw: "1.25", decimals: 6, want: "1250000"},
		{raw: "0.000001", decimals: 6, want: "1"},
		{raw: "1.0000001", decimals: 6, wantErr: true},
		{raw: "0", decimals: 6, wantErr: true},
		{raw: "-1", decimals: 6, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.raw, func(t *testing.T) {
			got, err := parseDecimalAmount(test.raw, test.decimals, "--amount")
			if test.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %s", got)
				}
				return
			}
			if err != nil || got.String() != test.want {
				t.Fatalf("got %v, %v; want %s", got, err, test.want)
			}
		})
	}
}

func TestOptionalTokenContractSelectsTransferType(t *testing.T) {
	if got := requestedAssetType(options{}); got != "trx" {
		t.Fatalf("omitted token contract selected %q; want trx", got)
	}
	if got := requestedAssetType(options{tokenContract: "TG3XXyExBkPp9nzdajDZsozEu4BkaSJozs"}); got != "trc20" {
		t.Fatalf("token contract selected %q; want trc20", got)
	}
}

func TestEncodeTRC20TransferParameters(t *testing.T) {
	const destination = "TV3nb5HYFe2xBEmyb3ETe93UGkjAhWyzrs"
	parameter, err := encodeTRC20TransferParameters(destination, big.NewInt(100))
	if err != nil {
		t.Fatal(err)
	}
	const want = "000000000000000000000041d148171f1ceeeb40d668c47d70e7e94e67977559" +
		"0000000000000000000000000000000000000000000000000000000000000064"
	if parameter != want {
		t.Fatalf("unexpected ABI parameters:\n got %s\nwant %s", parameter, want)
	}
}

func TestCreateTRC20TransactionValidatesSigningIntent(t *testing.T) {
	const (
		source      = "TPnBjYQEMo4Yd4866KCzXdi4a169KGd63n"
		destination = "TV3nb5HYFe2xBEmyb3ETe93UGkjAhWyzrs"
		contract    = "TG3XXyExBkPp9nzdajDZsozEu4BkaSJozs"
		feeLimit    = int64(100_000_000)
	)
	amount := big.NewInt(50)
	parameter, err := encodeTRC20TransferParameters(destination, amount)
	if err != nil {
		t.Fatal(err)
	}
	rawData := map[string]any{
		"expiration": time.Now().Add(time.Minute).UnixMilli(),
		"timestamp":  time.Now().UnixMilli(),
		"fee_limit":  feeLimit,
		"contract": []any{map[string]any{
			"type": "TriggerSmartContract",
			"parameter": map[string]any{"value": map[string]any{
				"owner_address":    source,
				"contract_address": contract,
				"call_value":       0,
				"data":             transferSelector + parameter,
			}},
		}},
	}
	rawJSON, err := json.Marshal(rawData)
	if err != nil {
		t.Fatal(err)
	}
	rawHex := "01020304"
	digest := sha256.Sum256([]byte{1, 2, 3, 4})
	txID := hex.EncodeToString(digest[:])

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/wallet/triggersmartcontract" {
			t.Errorf("unexpected RPC request (broadcast is forbidden): %s", request.URL.Path)
			http.Error(writer, "unexpected RPC request", http.StatusBadRequest)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if body["function_selector"] != "transfer(address,uint256)" || body["parameter"] != parameter || body["owner_address"] != source || body["contract_address"] != contract {
			t.Errorf("unexpected trigger request: %#v", body)
		}
		responseBody, err := json.Marshal(map[string]any{
			"result": map[string]any{"result": true},
			"txid":   txID,
			"transaction": map[string]any{
				"visible":      true,
				"txID":         txID,
				"raw_data":     json.RawMessage(rawJSON),
				"raw_data_hex": rawHex,
			},
		})
		if err != nil {
			t.Errorf("encode response: %v", err)
			http.Error(writer, "encode response", http.StatusInternalServerError)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(responseBody)
	}))
	defer server.Close()
	client := server.Client()

	network := networkConfig{name: "test", chain: nileChain, rpcBase: server.URL}
	transaction, raw, gotDigest, err := createTRC20Transaction(client, network, nil, source, destination, contract, amount, feeLimit)
	if err != nil {
		t.Fatal(err)
	}
	if transaction.TxID != txID || raw.FeeLimit != feeLimit || !bytes.Equal(gotDigest, digest[:]) {
		t.Fatalf("unexpected transaction validation result: tx=%s fee=%d digest=%x", transaction.TxID, raw.FeeLimit, gotDigest)
	}
}

// TestLegacyBCRecoverySignature consumes artifacts frozen by the old production
// writer. It deliberately has no fresh-fixture fallback. All inputs are public
// synthetic compatibility fixtures: TEST ONLY — NEVER FUND.
func TestLegacyBCRecoverySignature(t *testing.T) {
	inputPath := os.Getenv("MPC_RECOVERY_PROOF_INPUT")
	manifestPath := os.Getenv("MPC_LEGACY_CORE_MANIFEST")
	if inputPath == "" || manifestPath == "" {
		t.Skip("encrypted legacy recovery proof pending: supply frozen C02 MPC_RECOVERY_PROOF_INPUT and K01 MPC_LEGACY_CORE_MANIFEST; a skip is not recovery-readiness evidence")
	}
	var input legacyRecoveryInput
	readLegacyJSON(t, inputPath, &input)
	if input.Version != 1 || !canonicalKeyIDPattern.MatchString(input.KeyID) {
		t.Fatal("invalid frozen recovery input contract")
	}
	manifest := readLegacyManifest(t, manifestPath)
	keyPath := filepath.Join(t.TempDir(), "TEST-ONLY-NEVER-FUND-encryption-key.txt")
	if err := os.WriteFile(keyPath, []byte(input.EncodedKey), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := readEncryptionKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	paths := []string{
		filepath.Join(input.PrimaryDirectory, input.KeyID+".primary.json"),
		filepath.Join(input.RecoveryDirectory, input.KeyID+".recovery.json"),
	}
	before := [2][32]byte{legacyFileHash(t, paths[0]), legacyFileHash(t, paths[1])}
	defer func() {
		for index, path := range paths {
			if after := legacyFileHash(t, path); after != before[index] {
				t.Errorf("frozen ciphertext changed at %s", path)
			}
		}
	}()
	primary, err := loadArtifact(paths[0], key)
	if err != nil {
		t.Fatalf("load frozen Share B via production reader: %v", err)
	}
	defer primary.clear()
	recovery, err := loadArtifact(paths[1], key)
	if err != nil {
		t.Fatalf("load frozen Share C via production reader: %v", err)
	}
	defer recovery.clear()
	if err := validateArtifactPair(primary, recovery); err != nil {
		t.Fatal(err)
	}
	descriptor, err := base64.StdEncoding.DecodeString(input.DescriptorBase64)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(descriptor)
	for _, artifact := range []*loadedArtifact{primary, recovery} {
		accountPoint, err := btcec.ParsePubKey(artifact.accountPublic)
		if err != nil {
			t.Fatal(err)
		}
		if artifact.keyRef != input.KeyRef || artifact.sessionID != input.SessionID || artifact.descriptor.KeyID != input.KeyID ||
			!bytes.Equal(artifact.descriptorBytes, descriptor) || hex.EncodeToString(accountPoint.SerializeUncompressed()) != manifest.RootPublicKey || artifact.codecVersion != manifest.CodecVersion {
			t.Fatal("legacy artifact public identity or binding changed")
		}
		found := false
		for _, participant := range manifest.Participants {
			if participant.PartyID == artifact.partyID && fmt.Sprintf("%x", sha256.Sum256(artifact.shareBlob)) == participant.SHA256 {
				found = true
			}
		}
		if !found {
			t.Fatal("legacy artifact does not contain an unchanged K01 share")
		}
	}
	chainCode, err := chainCodeFromShare(primary.shareBlob)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(chainCode)
	if hex.EncodeToString(chainCode) != manifest.ChainCode {
		t.Fatal("legacy chain code changed")
	}
	t.Run("wrong encryption key", func(t *testing.T) {
		wrong := append([]byte(nil), key...)
		defer clear(wrong)
		wrong[0] ^= 1
		if _, err := loadArtifact(paths[0], wrong); err == nil {
			t.Fatal("wrong encryption key accepted")
		}
	})
	t.Run("corrupt artifact", func(t *testing.T) {
		contents, err := os.ReadFile(paths[0])
		if err != nil {
			t.Fatal(err)
		}
		defer clear(contents)
		corrupt := filepath.Join(t.TempDir(), "corrupt-primary.json")
		if err := os.WriteFile(corrupt, contents[:len(contents)/2], 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadArtifact(corrupt, key); err == nil {
			t.Fatal("truncated artifact accepted")
		}
	})
	verifiedPaths := make(map[string]bool)
	for _, frozen := range manifest.Signatures {
		if len(frozen.Parties) != 2 || frozen.Parties[0] != primary.partyID || frozen.Parties[1] != recovery.partyID {
			continue
		}
		verifiedPaths[frozen.Path] = true
		t.Run(frozen.Path, func(t *testing.T) {
			public := ""
			for _, child := range manifest.Children {
				if child.Path == frozen.Path {
					public = child.PublicKey
				}
			}
			if public == "" {
				t.Fatal("missing independent frozen public expectation")
			}
			digest, err := hex.DecodeString(frozen.Digest)
			if err != nil || len(digest) != 32 {
				t.Fatal("invalid frozen full digest")
			}
			defer clear(digest)
			derivation := legacyDerivation(frozen.Path, public)
			signature, err := signDigest(input.KeyID, derivation, digest, primary.partyID, recovery.partyID, primary.shareBlob, recovery.shareBlob)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(signature.GetM(), digest) {
				t.Fatalf("full digest bytes changed: got %x; want %x", signature.GetM(), digest)
			}
			if err := verifySignature(signature, public, digest); err != nil {
				t.Fatal(err)
			}
			encoded, err := encodeTronSignature(signature)
			if err != nil || len(encoded) != 130 {
				t.Fatal("invalid TRON signature packaging")
			}
			wrong := derivation
			wrong.DerivedPublicKey = manifest.RootPublicKey
			if _, err := signDigest(input.KeyID, wrong, digest, primary.partyID, recovery.partyID, primary.shareBlob, recovery.shareBlob); err == nil {
				t.Fatal("wrong derivation public binding accepted")
			}
		})
	}
	if len(verifiedPaths) != 2 || !verifiedPaths["/0/0"] || !verifiedPaths["/1/7"] {
		t.Fatal("frozen B+C proof requires both independent child paths /0/0 and /1/7")
	}
}

type legacyRecoveryInput struct {
	Version           int    `json:"version"`
	KeyRef            string `json:"keyRef"`
	EncodedKey        string `json:"encodedKey"`
	KeyID             string `json:"keyId"`
	SessionID         string `json:"sessionId"`
	DescriptorBase64  string `json:"descriptorBase64"`
	PrimaryDirectory  string `json:"primaryDirectory"`
	RecoveryDirectory string `json:"recoveryDirectory"`
}

type legacyCoreManifest struct {
	Warning       string
	CodecVersion  uint32
	RootPublicKey string
	ChainCode     string
	Participants  []struct{ PartyID, SHA256 string }
	Children      []struct{ Path, PublicKey string }
	Signatures    []struct {
		Parties      []string
		Path, Digest string
	}
}

func readLegacyJSON(t *testing.T, path string, target any) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(contents, target); err != nil {
		t.Fatal(err)
	}
}

func readLegacyManifest(t *testing.T, path string) legacyCoreManifest {
	t.Helper()
	var manifest legacyCoreManifest
	readLegacyJSON(t, path, &manifest)
	if manifest.Warning != "TEST ONLY — NEVER FUND" {
		t.Fatal("fixture is not marked TEST ONLY — NEVER FUND")
	}
	return manifest
}

func legacyFileHash(t *testing.T, path string) [32]byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(contents)
}

func legacyDerivation(path, public string) coretss.DerivationContext {
	return coretss.DerivationContext{
		ProfileID: "legacy-recovery-test-only", Chain: nileChain,
		Algorithm: coretss.AlgorithmECDSA, Curve: coretss.CurveSecp256k1,
		Scheme:          coretss.DerivationSchemeBIP32Secp256k1,
		PublicKeyFormat: coretss.PublicKeyFormatUncompressedHex,
		AccountPath:     tronAccountPath, ChildPath: path, FullPath: tronAccountPath + path,
		AddressEncoding: "tron_base58check", DerivedPublicKey: public,
	}
}
