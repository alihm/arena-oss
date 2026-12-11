# Echo game

FluxArena's example game server and the console's sample server: a game that implements Arena Contract level 1 and
nothing else, in one file you can read from top to bottom (`main.go`). Players join a match with their seat, and the
game sends back every datagram they send. Its test client is in `client/`.

## What it shows

| Step | Contract call | Where in `main.go` |
| --- | --- | --- |
| Listen on the game's ports on `0.0.0.0` | none: the agent and players come from outside the container | `run`, step 1 |
| Declare level 1 to the agent at `AGENT_URL` | `POST /v1/hello` | `hello` |
| Report liveness and the player count; obey drain and restart | `POST /v1/heartbeat` | `heartbeats` |
| Report ready, wait for a match, confirm it | `POST /v1/ready`, `GET /v1/allocation` | `run`, `play` |
| Admit a player only with a seat the agent accepts | `POST /v1/players/joined` | `join` |
| Report a player who left or went silent | `POST /v1/players/left` | `leave`, `sweep` |
| End the match when everyone left, or by `maxDurationS` after `allocatedAt` | `POST /v1/match/ended` | `play` |
| Take the next match in memory (`reset`), or exit with code 0 (`exit`, `restart`) | the reply to `match/ended` | `run` |

## Ports

The game listens on UDP ports 7001 to 7005. Its build declares the ones it uses: 7001 alone, or all five. Either
way one match runs at a time and players may join on any declared port. Players never see these container ports:
fleet maps each to a public port per deployment, and a player learns the public address from its assignment.

## The players' protocol

One JSON object per UDP datagram, defined in `wire/wire.go`. It is the echo game's own: the contract says nothing
about how players talk to a game, only that the game asks the agent about each player's seat.

| From | Message | Meaning |
| --- | --- | --- |
| player | `{"type":"join","matchId":"m1","playerId":"p1","seat":"<token>"}` | Join, resent until answered |
| game | `{"type":"joined","matchId":"m1"}` | Admitted |
| game | `{"type":"refused","reason":"bad_signature"}` | Refused: the agent's reason, `no_match` (not this match yet: try again) or `not_joined` |
| player | `{"type":"echo","data":"..."}` | Sent back as is; also keeps the player connected (silent for 10 s is gone) |
| player | `{"type":"leave"}` | Leaving |
| game | `{"type":"ended","matchId":"m1"}` | The match is over |

## The test client

`client/` joins as one player with the variables the conformance suite sets (`GAME_HOST`, `GAME_PORT`, `MATCH_ID`,
`PLAYER_ID`, `SEAT`), checks the echo, and stays until the match ends. Build your own game's test client the same
way, in its own image, and name it in the build's settings.

## Images

CI publishes the game as `sample-<version>` and its test client as `sample-client-<version>`, for amd64 and arm64,
from `images/sample/` (the version is `images/sample/VERSION`; a published tag never changes). Both run as user
65532 and need nothing else in the image. `make image-sample` builds them locally as `arena:sample-<version>` and
`arena:sample-client-<version>`.

## Run the conformance suite

```sh
go test ./examples/echo-game -run TestPassesConformance -v
```

builds the game, its client and the mock agent as images and runs the suite with one port and with five. With images
you built yourself:

```sh
arena contract test --image <echo-game image> --agent-image <mock agent image> \
  --ports 7001/udp --client-image <echo-client image>
```
