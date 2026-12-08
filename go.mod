module github.com/0gfoundation/0github

go 1.26.11

replace (
	github.com/0gfoundation/0g-storage-v2/0g-storage-client => ./third_party/0g-storage-v2/0g-storage-client
	github.com/0gfoundation/0g-storage-v2/0g-storage-common => ./third_party/0g-storage-v2/0g-storage-common
	github.com/0gfoundation/0g-storage-v2/0g-storage-kv => ./third_party/0g-storage-v2/0g-storage-kv
)

require (
	github.com/0gfoundation/0g-storage-v2/0g-storage-client v0.0.0
	github.com/0gfoundation/0g-storage-v2/0g-storage-common v0.2.0
	github.com/0gfoundation/0g-storage-v2/0g-storage-kv v0.2.0
	github.com/ethereum/go-ethereum v1.15.11
	github.com/yuin/goldmark v1.7.8
	google.golang.org/grpc v1.81.1
)

require (
	github.com/Microsoft/go-winio v0.6.2 // indirect
	github.com/StackExchange/wmi v1.2.1 // indirect
	github.com/bits-and-blooms/bitset v1.20.0 // indirect
	github.com/consensys/gnark-crypto v0.18.1 // indirect
	github.com/crate-crypto/go-eth-kzg v1.5.0 // indirect
	github.com/crate-crypto/go-ipa v0.0.0-20240724233137-53bbb0ceb27a // indirect
	github.com/deckarep/golang-set/v2 v2.6.0 // indirect
	github.com/decred/dcrd/dcrec/secp256k1/v4 v4.0.1 // indirect
	github.com/ethereum/c-kzg-4844/v2 v2.1.6 // indirect
	github.com/ethereum/go-verkle v0.2.2 // indirect
	github.com/fsnotify/fsnotify v1.6.0 // indirect
	github.com/go-ole/go-ole v1.3.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/gorilla/websocket v1.4.2 // indirect
	github.com/holiman/uint256 v1.3.2 // indirect
	github.com/shirou/gopsutil v3.21.4-0.20210419000835-c7a38de76ee5+incompatible // indirect
	github.com/supranational/blst v0.3.16 // indirect
	github.com/tklauser/go-sysconf v0.3.12 // indirect
	github.com/tklauser/numcpus v0.6.1 // indirect
	golang.org/x/crypto v0.48.0 // indirect
	golang.org/x/net v0.51.0 // indirect
	golang.org/x/sync v0.20.0 // indirect
	golang.org/x/sys v0.42.0 // indirect
	golang.org/x/text v0.34.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260226221140-a57be14db171 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)
