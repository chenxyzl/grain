.PHONY: proto

proto:
	protoc --version
	protoc --go_out=paths=source_relative:. ./internal/message/*.proto
	protoc --go_out=paths=source_relative:. ./internal/remote/remote.proto
	protoc --go-grpc_out=paths=source_relative:. ./internal/remote/remote.proto
