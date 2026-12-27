# Atlas

Atlas is the backend of the EchoVRCE community's Echo VR service: a fork of Nakama, written in Go (see `NOTICE`).

- The Echo VR code is in `server/evr_*.go` and `server/evr/`; most of the rest is Nakama's.
- Build: `go build ./...` with the Go version `go.mod` names; `just nakama` makes the program itself.
- Check: `gofmt -l` on the files you touched, and `go vet ./server/ ./server/evr/`.
- Test: `go test ./server/ ./server/evr/`. Tests that need a database are skipped unless one answers at `TEST_DB_URL`.
- A change comes with a test beside the code and reaches `main` through a pull request.
- Moderation is per guild, and a guild can choose to inherit another guild's suspensions.
- A comment that cites a rule or a "defect class" of AGENTS.md means the longer file of EchoTools/nakama at `a17f0c0e`.
