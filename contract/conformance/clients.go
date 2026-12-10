package conformance

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/runonflux/arena-oss/contract/agentapi"
)

// startClients runs the build's test client (Options.ClientImage, plan P1.2 D14) for match m twice, on the app's
// network: as the player with a good seat and as the one with a bad seat. It returns the clients' container names
// (none without a ClientImage).
func (s *session) startClients(ctx context.Context, m agentapi.MatchContext) ([]string, error) {
	if s.o.ClientImage == "" {
		return nil, nil
	}
	pin, err := s.remote.CertSHA256(ctx)
	if err != nil {
		return nil, err
	}
	var names []string
	for i, p := range m.Players {
		name := fmt.Sprintf("arenaclient%d_%s", i+1, s.o.App)
		s.created = append(s.created, name)
		args := []string{"run", "-d", "--name", name, "--network", s.net, "--label", "org.fluxarena.conformance=" + s.o.App,
			"-e", "GAME_HOST=" + s.game, "-e", "GAME_PORT=" + strconv.Itoa(m.ContainerPort),
			"-e", "MATCH_ID=" + m.MatchId, "-e", "PLAYER_ID=" + p.PlayerId, "-e", "SEAT=" + p.Seat, "-e", "SLOT_CERT_SHA256=" + pin}
		for _, e := range s.o.ClientEnv {
			args = append(args, "-e", e)
		}
		if _, err := s.docker(ctx, append(args, s.o.ClientImage)...); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	s.logf("test clients %s joining %s", strings.Join(names, ", "), m.MatchId)
	return names, nil
}

// clientsSaid describes how the test clients ended, for a check that could not run.
func (s *session) clientsSaid(ctx context.Context, clients []string) string {
	if len(clients) == 0 {
		return "the build names no test client to join as a player (plan P1.2 D14)"
	}
	var parts []string
	for _, c := range clients {
		state, err := s.docker(ctx, "inspect", "-f", "{{.State.Status}} {{.State.ExitCode}}", c)
		if err != nil {
			parts = append(parts, fmt.Sprintf("%s: %v", c, err))
			continue
		}
		log, _ := s.docker(ctx, "logs", "--tail", "3", c)
		parts = append(parts, fmt.Sprintf("test client %s: %s, said %q", c, state, strings.TrimSpace(log)))
	}
	return strings.Join(parts, "; ")
}

// gameUser returns the user and group the game image runs as: its config's User ("" is root), with a name looked
// up in the image's /etc/passwd and /etc/group as Docker does. A user without a group takes the group in
// /etc/passwd, or 0 for a numeric user that file does not list.
func (s *session) gameUser(ctx context.Context) (uid, gid int, err error) {
	spec, err := s.docker(ctx, "image", "inspect", "-f", "{{.Config.User}}", s.o.Image)
	if err != nil {
		if _, perr := s.docker(ctx, "pull", "-q", s.o.Image); perr != nil {
			return 0, 0, perr
		}
		if spec, err = s.docker(ctx, "image", "inspect", "-f", "{{.Config.User}}", s.o.Image); err != nil {
			return 0, 0, err
		}
	}
	user, group, _ := strings.Cut(spec, ":")
	if user == "" {
		return 0, 0, nil
	}
	_, uerr := strconv.Atoi(user)
	_, gerr := strconv.Atoi(group)
	var passwd, groups []byte
	if uerr != nil || group == "" {
		if passwd, err = s.imageFile(ctx, "/etc/passwd"); err != nil && uerr != nil {
			return 0, 0, fmt.Errorf("conformance: the image runs as %q but has no /etc/passwd: %w", user, err)
		}
	}
	if group != "" && gerr != nil {
		if groups, err = s.imageFile(ctx, "/etc/group"); err != nil {
			return 0, 0, fmt.Errorf("conformance: the image runs as group %q but has no /etc/group: %w", group, err)
		}
	}
	uid, gid, err = resolveUser(user, group, passwd, groups)
	return uid, gid, err
}

// resolveUser resolves user and group (names or numbers) against an image's /etc/passwd and /etc/group.
func resolveUser(user, group string, passwd, groups []byte) (uid, gid int, err error) {
	gid = -1
	if n, err := strconv.Atoi(user); err == nil {
		uid = n
		if f := findEntry(passwd, func(f []string) bool { return len(f) > 3 && f[2] == user }); f != nil {
			gid, _ = strconv.Atoi(f[3])
		}
	} else {
		f := findEntry(passwd, func(f []string) bool { return len(f) > 3 && f[0] == user })
		if f == nil {
			return 0, 0, fmt.Errorf("conformance: user %q is not in the image's /etc/passwd", user)
		}
		if uid, err = strconv.Atoi(f[2]); err != nil {
			return 0, 0, fmt.Errorf("conformance: /etc/passwd: %w", err)
		}
		gid, _ = strconv.Atoi(f[3])
	}
	switch n, err := strconv.Atoi(group); {
	case group == "":
		gid = max(gid, 0)
	case err == nil:
		gid = n
	default:
		f := findEntry(groups, func(f []string) bool { return len(f) > 2 && f[0] == group })
		if f == nil {
			return 0, 0, fmt.Errorf("conformance: group %q is not in the image's /etc/group", group)
		}
		if gid, err = strconv.Atoi(f[2]); err != nil {
			return 0, 0, fmt.Errorf("conformance: /etc/group: %w", err)
		}
	}
	return uid, gid, nil
}

// findEntry returns the fields of the first line of a colon-separated file that match.
func findEntry(file []byte, match func([]string) bool) []string {
	sc := bufio.NewScanner(bytes.NewReader(file))
	for sc.Scan() {
		if f := strings.Split(sc.Text(), ":"); match(f) {
			return f
		}
	}
	return nil
}

// imageFile reads a file of the game image, without running it: `docker cp` from a created container.
func (s *session) imageFile(ctx context.Context, path string) ([]byte, error) {
	name := "arenafiles_" + s.o.App
	if _, err := s.docker(ctx, "create", "--name", name, s.o.Image); err != nil {
		return nil, err
	}
	defer func() { _, _ = s.docker(context.WithoutCancel(ctx), "rm", "-f", name) }()
	out, err := s.dockerBytes(ctx, "cp", name+":"+path, "-") // a tar archive of the one file
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(bytes.NewReader(out))
	if _, err := tr.Next(); err != nil {
		return nil, err
	}
	return io.ReadAll(tr)
}
