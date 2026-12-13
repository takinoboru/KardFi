module github.com/takinoboru/KardFi

go 1.26.3

replace (
	github.com/1239t/swu-go => ./mobilecore/third_party/swu-go
	proletarius.local/core => ./mobilecore
)

require (
	github.com/makiuchi-d/gozxing v0.1.1
	golang.org/x/image v0.48.0
	golang.org/x/net v0.39.0
	golang.org/x/sys v0.50.0
	proletarius.local/core v0.0.0
)

require (
	github.com/1239t/swu-go v0.0.1 // indirect
	github.com/VoiceBlender/goamr-nb v1.1.0 // indirect
	github.com/damonto/euicc-go v1.2.0 // indirect
	github.com/damonto/wwan-go v0.0.1 // indirect
	github.com/emiago/sipgo v1.5.0 // indirect
	github.com/gobwas/httphead v0.1.0 // indirect
	github.com/gobwas/pool v0.2.1 // indirect
	github.com/gobwas/ws v1.3.2 // indirect
	github.com/google/btree v1.1.2 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/icholy/digest v1.1.0 // indirect
	github.com/iniwex5/netlink v1.3.3 // indirect
	github.com/songgao/water v0.0.0-20200317203138-2b4b6d7c09d8 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	github.com/warthog618/sms v0.3.0 // indirect
	go.uber.org/multierr v1.10.0 // indirect
	go.uber.org/zap v1.27.1 // indirect
	go.yaml.in/yaml/v3 v3.0.4 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.44.0 // indirect
	golang.org/x/time v0.5.0 // indirect
	golang.org/x/xerrors v0.0.0-20220907171357-04be3eba64a2 // indirect
	gvisor.dev/gvisor v0.0.0-20240521174809-5eedbf551134 // indirect
)
