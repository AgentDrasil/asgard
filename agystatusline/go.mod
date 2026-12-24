module github.com/AgentDrasil/asgard/agystatusline

go 1.27.5

require (
	github.com/AgentDrasil/asgard/pkg/version v0.0.0
	github.com/stretchr/testify v1.12.1
)

replace github.com/AgentDrasil/asgard/pkg/version => ../pkg/version

require go.yaml.in/yaml/v3 v3.0.6 // indirect
