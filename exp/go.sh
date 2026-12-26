#!/bin/bash
# Go runtime questions on an idle Mac
set -e
sysctl -n hw.ncpu; go version
cp exp/hunt_pipeline_test.go.txt internal/pipeline/hunt_test.go
go test -c -o /tmp/p.test ./internal/pipeline; cp /tmp/p.test /tmp/q.test
cd internal/pipeline
for p in 1 "$(sysctl -n hw.ncpu)"; do for gc in 100 off; do echo "## GOMAXPROCS=$p GOGC=$gc"; GOMAXPROCS=$p GOGC=$gc /tmp/p.test -test.run 'HuntOwnTime|HuntLog' -test.v | grep -E 'OWN|LOG'; done; done
/tmp/p.test -test.run HuntRunner -test.v | grep RUN
cd ../..; mkdir /tmp/sql; cp exp/sql/main.go.txt /tmp/sql/main.go; cd /tmp/sql; go mod init sqlbench >/dev/null 2>&1; go get modernc.org/sqlite@v1.60.1 github.com/mattn/go-sqlite3 >/dev/null 2>&1; go build -o b . && ./b
