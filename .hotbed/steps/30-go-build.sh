# hotbed: every-pull
go version; if [ -n "$(go list ./... 2>/dev/null)" ]; then go build ./... && go test -count=1 -run NONE ./... >/dev/null; fi
