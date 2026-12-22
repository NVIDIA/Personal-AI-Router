module nvpair-engine-manager

go 1.25.0

require (
	github.com/stretchr/testify v1.12.1
	golang.org/x/mod v0.12.0
	nvpair-shared v0.0.0-00010101000000-000000000000
)

require (
	github.com/ebitengine/purego v0.10.2 // indirect
	github.com/go-ole/go-ole v1.2.6 // indirect
	github.com/lufia/plan9stats v0.0.0-20211012122336-39d0f177ccd0 // indirect
	github.com/power-devops/perfstat v0.0.0-20240221224432-82ca36839d55 // indirect
	github.com/tklauser/go-sysconf v0.3.16 // indirect
	github.com/tklauser/numcpus v0.11.0 // indirect
	github.com/yusufpapurcu/wmi v1.2.4 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
)

replace nvpair-shared => ../shared

require (
	github.com/Microsoft/go-winio v0.6.2 // indirect
	github.com/shirou/gopsutil/v4 v4.26.7
	golang.org/x/net v0.58.0
	golang.org/x/sys v0.47.0
)
