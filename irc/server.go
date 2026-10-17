package irc

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sparques/kiss"
	"go.bug.st/serial"
)

type UserMap map[string]*User

const defaultTNCBaud = 115200

var defaultTNCRetryDelays = []time.Duration{
	time.Second,
	10 * time.Second,
	time.Minute,
}

func nickKey(nick string) string {
	return strings.ToLower(nick)
}

func channelKey(channel string) string {
	return strings.ToLower(channel)
}

// Server represents the IRC server
type Server struct {
	*sync.Mutex    `json:"-"`
	Name           string
	Users          UserMap
	Channels       map[string]*Channel
	MOTD           func() string `json:"-"`
	UserPurgeAfter time.Duration
	// AutoJoin causes Local() users to automatically join channels they
	// get messages for.
	AutoJoin       bool
	Debug          bool
	Announce       bool
	exitch         chan error
	tncMu          sync.RWMutex
	tnc            *kiss.TNC
	tncport        int
	tncConnect     func() (*kiss.TNC, error)
	tncRetryDelays []time.Duration
	tncRetryWait   func(time.Duration)
}

func NewServer() *Server {
	return &Server{
		Mutex:          &sync.Mutex{},
		Name:           "server",
		Users:          make(UserMap),
		Channels:       make(map[string]*Channel),
		UserPurgeAfter: 24 * time.Hour,
		exitch:         make(chan error),
	}
}

func (s *Server) Nick(nick string) *User {
	s.Lock()
	defer s.Unlock()
	return s.Users[nickKey(nick)]
}

func (s *Server) Serve(listenAddr string) error {
	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	defer listener.Close()

	log.Printf("%s server started. Listening on %s", s.Name, listenAddr)
	go s.handleTNC()

	go s.PingPong()

	go s.userPurge()

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				if strings.HasSuffix(err.Error(), "use of closed network connection") {
					return
				}
				log.Printf("Error accepting connection: %v\n", err)
				continue
			}
			log.Printf("New connection on %s\n", conn.RemoteAddr())
			go s.handleConnection(conn)
		}
	}()

	return <-s.exitch
}

func (s *Server) Exit(err error) {
	s.exitch <- err
}

func (s *Server) CommandPort() io.ReadWriter {
	return s.currentTNC().CommandPort(uint8(s.tncport))
}

func (s *Server) currentTNC() *kiss.TNC {
	s.tncMu.RLock()
	defer s.tncMu.RUnlock()
	return s.tnc
}

func (s *Server) setTNC(tnc *kiss.TNC) {
	s.tncMu.Lock()
	s.tnc = tnc
	s.tncMu.Unlock()
}

// SetHardware sends a KISS SetHardware frame and waits briefly for the TNC's
// reply. Many TNCs (direwolf included) never answer, and an unbounded read
// would hang the caller.
// ponytail: a timed-out read stays parked and eats the next reply; add a reply router if that bites.
func (s *Server) SetHardware(cmd string) (string, error) {
	port := s.CommandPort()
	if _, err := port.Write(kiss.WithCommand(kiss.FrameTypeSetHardware, []byte(cmd))); err != nil {
		return "", err
	}
	replies := make(chan string, 1)
	go func() {
		buf := make([]byte, 1024)
		if n, err := port.Read(buf); err == nil {
			replies <- string(buf[:min(n, len(buf))])
		}
	}()
	select {
	case reply := <-replies:
		return reply, nil
	case <-time.After(2 * time.Second):
		return "", errors.New("no reply from TNC")
	}
}

func (s *Server) debugf(format string, v ...any) {
	if s.Debug {
		log.Printf(format, v...)
	}
}

type logWriter struct {
	server *Server
}

// LogWriter returns a writer that sends each log line to connected IRC
// clients as a server NOTICE.
func (s *Server) LogWriter() io.Writer {
	return logWriter{server: s}
}

func (w logWriter) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.ReplaceAll(string(p), "\r", ""), "\n") {
		if line == "" {
			continue
		}
		w.server.noticeLocalUsers(line)
	}
	return len(p), nil
}

func (s *Server) noticeLocalUsers(message string) {
	s.Lock()
	users := make([]*User, 0, len(s.Users))
	for _, user := range s.Users {
		if user.Local() {
			users = append(users, user)
		}
	}
	serverName := s.Name
	s.Unlock()

	for _, user := range users {
		fmt.Fprintf(user, ":%s NOTICE %s :%s\r\n", serverName, user.Nick, message)
	}
}

func (s *Server) userPurge() {
	for {
		s.Lock()
		for _, ch := range s.Channels {
			ch.Lock()
			for nick, user := range ch.Users {
				// local users stay until they part or disconnect; their client
				// still shows them as joined
				if !user.Local() && time.Since(user.LastSeen) > s.UserPurgeAfter {
					delete(ch.Users, nick)
				}
			}
			ch.Unlock()
		}
		s.Unlock()

		time.Sleep(time.Hour)
	}
}

func replyNick(user *User) string {
	if user.Nick == "" {
		return "*"
	}
	return user.Nick
}

func (s *Server) Channel(name string) *Channel {
	s.Lock()
	defer s.Unlock()
	key := channelKey(name)
	ch, ok := s.Channels[key]
	if ok {
		return ch
	}
	s.Channels[key] = NewChannel(name)
	return s.Channels[key]
}

func parse(line string) []string {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}

	var args []string
	if strings.HasPrefix(line, ":") {
		prefix, rest, ok := strings.Cut(line[1:], " ")
		args = append(args, prefix)
		if !ok {
			return args
		}
		line = strings.TrimSpace(rest)
	}

	for line != "" {
		if strings.HasPrefix(line, ":") {
			args = append(args, line[1:])
			break
		}
		arg, rest, ok := strings.Cut(line, " ")
		args = append(args, arg)
		if !ok {
			break
		}
		line = strings.TrimSpace(rest)
	}

	return args
}

// ConnectTNC connects to a TNC via tcp or serial.
func (s *Server) ConnectTNC(addr string, tncport int) (err error) {
	serialAddr, baud, isSerial, err := parseSerialTNCAddress(addr)
	if err != nil {
		return err
	}
	if isSerial {
		s.tncConnect = func() (*kiss.TNC, error) {
			mode := &serial.Mode{BaudRate: baud}
			port, err := serial.Open(serialAddr, mode)
			if err != nil {
				return nil, fmt.Errorf("could not open serial port for kiss tnc: %w", err)
			}
			log.Printf("Connected to TNC port %d at %s, %d baud", tncport, serialAddr, mode.BaudRate)
			return kiss.NewTNC(port), nil
		}
	} else {
		s.tncConnect = func() (*kiss.TNC, error) {
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				return nil, fmt.Errorf("could not connect to kiss tnc: %w", err)
			}
			log.Printf("Connected to TNC port %d at %s", tncport, addr)
			return kiss.NewTNC(conn), nil
		}
	}
	s.tncport = tncport
	s.tncRetryDelays = defaultTNCRetryDelays
	s.tncRetryWait = time.Sleep
	tnc, err := s.tncConnect()
	if err == nil {
		s.setTNC(tnc)
	}
	return err
}

func parseSerialTNCAddress(addr string) (port string, baud int, ok bool, err error) {
	baud = defaultTNCBaud
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", baud, false, nil
	}

	forcedSerial := false
	if serialAddr, found := strings.CutPrefix(addr, "serial:"); found {
		forcedSerial = true
		addr = strings.TrimSpace(serialAddr)
		if addr == "" {
			return "", baud, true, errors.New("serial TNC address is empty")
		}
	}

	if !forcedSerial && !looksLikeSerialPort(addr) {
		return "", baud, false, nil
	}

	port = addr
	if base, suffix, found := strings.Cut(port, ":"); found && suffix != "" {
		if !allDigits(suffix) {
			return "", baud, true, fmt.Errorf("invalid baudrate %q", suffix)
		}
		parsedBaud, err := strconv.Atoi(suffix)
		if err != nil {
			return "", baud, true, fmt.Errorf("could not extract baudrate from addr: %w", err)
		}
		if parsedBaud <= 0 {
			return "", baud, true, fmt.Errorf("invalid baudrate %d", parsedBaud)
		}
		port = base
		baud = parsedBaud
	}

	return port, baud, true, nil
}

func looksLikeSerialPort(addr string) bool {
	switch {
	case strings.HasPrefix(addr, "/dev/"):
		return true
	case strings.HasPrefix(addr, `\\.\`):
		return true
	default:
		return isWindowsCOMPort(addr)
	}
}

func isWindowsCOMPort(addr string) bool {
	port := addr
	if base, _, found := strings.Cut(port, ":"); found {
		port = base
	}
	port = strings.ToUpper(port)
	if !strings.HasPrefix(port, "COM") || len(port) == len("COM") {
		return false
	}
	return allDigits(port[len("COM"):])
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

// OpenTNC opens a file (likely a pty) for a TNC. This can be used for a
// real hardware serial port TNC, or direwolf's pty interface to its
// kiss TNC.
func (s *Server) OpenTNC(path string) error {
	fh, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("could not open %s kiss tnc: %w", path, err)
	}
	s.setTNC(kiss.NewTNC(fh))
	return nil
}

func (s *Server) handleTNC() {
	buf := make([]byte, 1024*512)
	for {
		port := s.currentTNC().Port(uint8(s.tncport))
		buf = buf[0:1024]
		n, err := port.Read(buf)
		if err != nil {
			log.Printf("error reading from TNC port: %s", err)
			s.setTNC(nil)
			if err := s.reconnectTNC(); err != nil {
				s.Exit(err)
				return
			}
			continue
		}
		// TODO: error handling.
		buf = buf[:n]

		// replace \n just in case...
		args := parse(strings.ReplaceAll(string(buf), "\n", " "))

		s.debugf("<TNC> %v", args)

		if len(args) < 3 {
			continue
		}

		// only let PRIVMSG, NOTICE, and topic through
		if !slices.Contains([]string{"PRIVMSG", "NOTICE", "TOPIC", "PART"}, args[1]) {
			continue
		}

		// track seen users
		incomingUser := NewUser("", io.Discard)
		incomingUser.Parse(args[0])

		if incomingUser.Nick == "" {
			continue
		}
		// add user to server if not previously seen
		s.Lock()
		if existingUser := s.Users[nickKey(incomingUser.Nick)]; existingUser == nil {
			s.Users[nickKey(incomingUser.Nick)] = incomingUser
		} else if !existingUser.Local() {
			incomingUser = existingUser
		}
		// If a local user holds this nick, the radio user stays untracked.
		// Reusing the local user would make the message look like ours and
		// send() would retransmit it.
		s.Unlock()

		// do user-level ban check here?

		if args[1] == "PART" {
			reason := "leaving channel"
			if len(args) > 3 {
				reason = args[3]
			}
			s.partChannel(incomingUser, args[2], reason)
			continue
		}

		// if target is channel
		if strings.HasPrefix(args[2], "#") {
			// create channel if it doesn't exist
			ch := s.Channel(args[2])

			// add user to channel if not already there
			s.Lock()
			_, inChannel := ch.Users[nickKey(incomingUser.Nick)]
			s.Unlock()
			if !inChannel {
				s.joinChannel(incomingUser, ch.Name)
			}

			if s.AutoJoin {
				var usersToJoin []*User
				s.Lock()
				for _, u := range s.Users {
					_, ok := ch.Users[nickKey(u.Nick)]
					if u.Local() && !ok && !slices.Contains(u.partedChannels, channelKey(ch.Name)) {
						usersToJoin = append(usersToJoin, u)
					}
				}
				s.Unlock()
				for _, u := range usersToJoin {
					s.joinChannel(u, args[2])
				}
			}
		}

		switch {
		case args[1] == "TOPIC":
			s.setTopic(incomingUser, s.Channel(args[2]), strings.Join(args[3:], " "))
		default:
			if len(args) < 4 {
				continue
			}
			s.send(incomingUser, args[1], args[2], args[3])
		}
	}

}

// handleConnection handles an incoming connection
func (s *Server) handleConnection(conn net.Conn) {
	defer conn.Close()

	scanner := bufio.NewScanner(conn)

	var hijack = struct {
		io.Writer
		io.Reader
	}{
		// Writer: io.MultiWriter(conn, os.Stdout),
		Writer: io.MultiWriter(conn),
		Reader: conn,
	}

	user := NewUser("", hijack)
	user.local = true
	user.conn = conn

	// Handle commands
	for scanner.Scan() {
		if s.handleCommand(user, strings.TrimSpace(scanner.Text())) {
			s.removeUser(user)
			return
		}
	}
	if err := scanner.Err(); err != nil {
		log.Printf("<%s@%s> Disconnected: %s\n", user.ID(), conn.RemoteAddr(), err)
	}
	s.removeUser(user)
}

func (s *Server) removeUser(user *User) {
	s.Lock()
	defer s.Unlock()

	delete(s.Users, nickKey(user.Nick))
	for _, ch := range s.Channels {
		// need to add quit message
		delete(ch.Users, nickKey(user.Nick))
	}
}

func (s *Server) reconnectTNC() error {
	if s.tncConnect == nil {
		return errors.New("lost connection to TNC")
	}

	var lastErr error
	wait := s.tncRetryWait
	if wait == nil {
		wait = time.Sleep
	}
	for attempt, delay := range s.tncRetryDelays {
		log.Printf("TNC reconnect attempt %d of %d in %s", attempt+1, len(s.tncRetryDelays), delay)
		wait(delay)

		tnc, err := s.tncConnect()
		if err == nil {
			s.setTNC(tnc)
			return nil
		}
		lastErr = err
		log.Printf("TNC reconnect attempt %d failed: %v", attempt+1, err)
	}

	return fmt.Errorf("lost connection to TNC after %d reconnect attempts: %w", len(s.tncRetryDelays), lastErr)
}

func (s *Server) acceptUser(user *User) {
	if user.Nick == "" {
		return
	}
	s.reply(user, RPL_WELCOME, user.Nick, "Connected.")
	s.reply(user, RPL_YOURHOST, user.Nick, fmt.Sprintf("Your host is %s.", s.Name))
	s.reply(user, RPL_CREATED, user.Nick, "Server is ready.")

	log.Printf("Accepted user %s.\n", user.ID())
	s.Lock()
	s.Users[nickKey(user.Nick)] = user
	s.Unlock()

	// Announce after registration so the transmission carries the callsign.
	if s.Announce && s.currentTNC() != nil {
		s.transmit(":%s NOTICE #hamirc :hamirc - IRC for Amateur Radio - https://github.com/sparques/hamirc", user.ID())
	}

	s.motd(user)
}

func (s *Server) motd(user *User) {
	if s.MOTD == nil {
		return
	}
	s.reply(user, RPL_MOTDSTART, user.Nick, "- Message of the Day")
	for _, line := range strings.Split(s.MOTD(), "\n") {
		s.reply(user, RPL_MOTD, user.Nick, line)
	}
	s.reply(user, RPL_ENDOFMOTD, user.Nick, "End of /MOTD command.")
}

func (s *Server) PingPong() {
	for {
		time.Sleep(2 * time.Minute)
		s.Lock()
		for _, user := range s.Users {
			if user.Local() {
				fmt.Fprintf(user, "PING :LAG%d\r\n", time.Now().Unix())
			}
		}
		s.Unlock()
	}
}

// handleCommand processes IRC commands
func (s *Server) handleCommand(user *User, line string) (quit bool) {
	args := parse(line)
	if len(args) == 0 {
		return
	}
	command := strings.ToUpper(args[0])

	remoteAddr := "<unknown>"
	if user.conn != nil {
		remoteAddr = user.conn.RemoteAddr().String()
	}
	s.debugf("<%s@%s> %s", user.Nick, remoteAddr, args)
	if user.Nick == "" {
		switch command {
		case "NICK", "USER", "CAP":
		default:
			s.reply(user, ERR_NOTREGISTERED, replyNick(user), command, "You have not registered")
			return
		}
	}

	if cmdFunc, ok := cmdSet[command]; ok {
		return cmdFunc(s, user, args)
	} else {
		s.reply(user, ERR_UNKNOWNCOMMAND, replyNick(user), command, "Unknown command")
	}

	return
}

func (s *Server) reply(user *User, args ...string) {
	if len(args) == 0 {
		return
	}
	lineArgs := append([]string(nil), args...)
	if len(lineArgs) > 1 && !strings.HasPrefix(lineArgs[len(lineArgs)-1], ":") {
		lineArgs[len(lineArgs)-1] = ":" + lineArgs[len(lineArgs)-1]
	}
	fmt.Fprintf(user, ":%s %s\r\n", s.Name, strings.Join(lineArgs, " "))
}

// changeNick changes a user's nickname
func (s *Server) changeNick(user *User, newNick string) {
	s.Lock()

	newNickLower := nickKey(newNick)
	oldNickLower := nickKey(user.Nick)

	// Check if the new nickname is already in use
	// allow person to snag a remote user though
	existingUser, ok := s.Users[newNickLower]
	if ok && existingUser != user && existingUser.Local() {
		s.Unlock()
		s.reply(user, ERR_NICKNAMEINUSE, replyNick(user), newNick, "Nickname is already in use")
		return
	}

	// Update the server's user list
	oldNick := user.Nick
	user.Nick = newNick
	// The user must always see their own NICK, or their client keeps the
	// old nick and won't recognize its own JOINs.
	recipients := []*User{user}
	if oldNickLower != "" {
		delete(s.Users, oldNickLower)
		s.Users[newNickLower] = user
	} else if user.Callsign != "" {
		s.Users[newNickLower] = user
	}

	for _, ch := range s.Channels {
		if _, ok := ch.Users[oldNickLower]; ok {
			delete(ch.Users, oldNickLower)
			ch.Users[newNickLower] = user
			for _, chUser := range ch.Users {
				recipients = append(recipients, chUser)
			}
		}
	}
	s.Unlock()

	if oldNick == "" {
		return
	}

	for _, recipient := range uniqueUsers(recipients) {
		fmt.Fprintf(recipient, ":%s NICK :%s\r\n", oldNick, newNick)
	}
}

func uniqueUsers(users []*User) []*User {
	seen := make(map[*User]struct{}, len(users))
	unique := make([]*User, 0, len(users))
	for _, user := range users {
		if _, ok := seen[user]; ok {
			continue
		}
		seen[user] = struct{}{}
		unique = append(unique, user)
	}
	return unique
}

func (s *Server) listUsers(user *User, mask string) {
	s.Lock()
	defer s.Unlock()

	// who response:Is there
	// 352 <channel> <user> <host> <server> <nick> <status> :<hopcount> <realname>

	switch {
	case strings.HasPrefix(mask, "#"):
		if ch, ok := s.Channels[channelKey(mask)]; ok {
			for _, u := range ch.Users {
				fmt.Fprintf(user, ":%s 352 %s %s %s * * %s %s :1 %s\r\n", s.Name, user.Nick, ch.Name, u.Callsign, u.Nick, u.Status(), u.RealName)
			}
		}
	case mask == "*":
		s.debugf("Listing all users for %s", user.Nick)
		for _, u := range s.Users {
			fmt.Fprintf(user, ":%s 352 %s * %s * * %s %s :1 %s\r\n", s.Name, user.Nick, u.Callsign, u.Nick, u.Status(), u.RealName)
		}
	default:
		// treat as user
		for _, u := range s.Users {
			if u.ID() == mask || u.Nick == mask {
				// server caller channel user host server nick status :hopcount realname
				fmt.Fprintf(user, ":%s 352 %s * %s * * %s %s :1 %s\r\n", s.Name, user.Nick, u.Callsign, u.Nick, u.Status(), u.RealName)
				return
			}
		}
	}
}

func (s *Server) send(sender *User, cmd, target, msg string) {
	s.Lock()

	// update LastSeen
	sender.LastSeen = time.Now()
	senderID := sender.ID()

	transmit := sender.Local() && s.currentTNC() != nil

	var recipients []*User
	if strings.HasPrefix(target, "#") {
		ch, ok := s.Channels[channelKey(target)]
		if !ok {
			s.Unlock()
			return
		}
		for _, u := range ch.Users {
			if u == sender && cmd != "PART" {
				continue
			}
			if slices.Contains(u.partedChannels, channelKey(target)) {
				continue
			}
			recipients = append(recipients, u)
		}
	} else if targetUser, ok := s.Users[nickKey(target)]; ok {
		recipients = append(recipients, targetUser)
	}
	s.Unlock()

	// Transmit local messages via radio after releasing the server lock.
	if transmit {
		s.transmit(":%s %s %s :%s", senderID, cmd, target, msg)
	}

	for _, recipient := range recipients {
		fmt.Fprintf(recipient, ":%s %s %s :%s\r\n", senderID, cmd, target, msg)
	}
}

// transmit sends one line over the radio.
func (s *Server) transmit(format string, args ...any) {
	tnc := s.currentTNC()
	if tnc == nil {
		return
	}
	if _, err := fmt.Fprintf(tnc.Port(uint8(s.tncport)), format, args...); err != nil {
		log.Printf("error transmitting to TNC: %v", err)
	}
}

func (s *Server) Notice(sender *User, target string, msg string) {
	s.send(sender, "NOTICE", target, msg)
}

func (s *Server) Privmsg(sender *User, target string, msg string) {
	s.send(sender, "PRIVMSG", target, msg)
}

// joinChannel adds a user to a channel
func (s *Server) joinChannel(user *User, channelName string) {
	s.Lock()
	key := channelKey(channelName)
	channel, exists := s.Channels[key]
	if !exists {
		channel = NewChannel(channelName)
		s.Channels[key] = channel
	}
	user.partedChannels = slices.DeleteFunc(user.partedChannels, func(ch string) bool { return ch == key })
	channel.Users[nickKey(user.Nick)] = user

	recipients := make([]*User, 0, len(channel.Users))
	for _, u := range channel.Users {
		recipients = append(recipients, u)
	}
	topic := channel.Topic
	s.Unlock()

	userID := user.ID()
	for _, recipient := range recipients {
		fmt.Fprintf(recipient, ":%s JOIN :%s\r\n", userID, channelName)
	}

	if topic == "" {
		s.reply(user, RPL_NOTOPIC, user.Nick, channelName, "No topic is set")
	} else {
		s.reply(user, RPL_TOPIC, user.Nick, channelName, topic)
	}

	s.listNames(user, []string{channelName})
}

type namesReply struct {
	channel string
	nicks   []string
}

func (s *Server) listNames(user *User, requestedChannels []string) {
	s.Lock()

	var replies []namesReply
	if requestedChannels != nil {
		replies = make([]namesReply, 0, len(requestedChannels))
		for _, requestedChannel := range requestedChannels {
			if requestedChannel == "" {
				continue
			}
			channelName := requestedChannel
			var nicks []string
			if channel := s.Channels[channelKey(requestedChannel)]; channel != nil {
				channelName = channel.Name
				nicks = channelNicks(channel)
			}
			replies = append(replies, namesReply{channel: channelName, nicks: nicks})
		}
	} else {
		channels := make([]*Channel, 0, len(s.Channels))
		channelUsers := make(map[string]struct{})
		for _, channel := range s.Channels {
			channels = append(channels, channel)
			for _, channelUser := range channel.Users {
				channelUsers[nickKey(channelUser.Nick)] = struct{}{}
			}
		}
		slices.SortFunc(channels, func(a, b *Channel) int {
			return strings.Compare(channelKey(a.Name), channelKey(b.Name))
		})
		for _, channel := range channels {
			replies = append(replies, namesReply{channel: channel.Name, nicks: channelNicks(channel)})
		}

		var unchanneled []string
		for _, serverUser := range s.Users {
			if _, ok := channelUsers[nickKey(serverUser.Nick)]; !ok {
				unchanneled = append(unchanneled, serverUser.Nick)
			}
		}
		if len(unchanneled) > 0 {
			slices.Sort(unchanneled)
			replies = append(replies, namesReply{channel: "*", nicks: unchanneled})
		}
		if len(replies) == 0 {
			replies = append(replies, namesReply{channel: "*"})
		}
	}

	s.Unlock()

	for _, reply := range replies {
		if len(reply.nicks) > 0 {
			s.reply(user, RPL_NAMREPLY, user.Nick, "=", reply.channel, strings.Join(reply.nicks, " "))
		}
		s.reply(user, RPL_ENDOFNAMES, user.Nick, reply.channel, "End of /NAMES list")
	}
}

func channelNicks(channel *Channel) []string {
	nicks := make([]string, 0, len(channel.Users))
	for _, channelUser := range channel.Users {
		nicks = append(nicks, channelUser.Nick)
	}
	slices.Sort(nicks)
	return nicks
}

func (s *Server) partChannel(user *User, channelName, reason string) bool {
	s.Lock()
	ch, ok := s.Channels[channelKey(channelName)]
	if !ok {
		s.Unlock()
		return false
	}
	// compare pointers: a local user may share a nick with a radio user
	if ch.Users[nickKey(user.Nick)] != user {
		s.Unlock()
		return false
	}
	s.Unlock()

	s.send(user, "PART", channelName, reason)

	s.Lock()
	delete(ch.Users, nickKey(user.Nick))
	s.Unlock()

	return true
}

func (s *Server) userHost(user *User, nicks []string) {
	s.Lock()
	defer s.Unlock()

	//:irc.example.com 302 Sparques :Nick1=-user1@host1 Nick2=+user2@host2
	var replies []string
	for _, nick := range nicks {
		u, ok := s.Users[nickKey(nick)]
		if !ok {
			continue
		}
		replies = append(replies, fmt.Sprintf("%s=-%s@%s", nick, u.Callsign, strings.ReplaceAll(u.RealName, " ", "_")))
	}
	fmt.Fprintf(user, ":%s 302 %s :%s\r\n", s.Name, user.Nick, strings.Join(replies, " "))
}

func (s *Server) quit(user *User, reason string) {
	s.Lock()
	var recipients []*User
	for _, ch := range s.Channels {
		if ch.Users[nickKey(user.Nick)] != user {
			continue
		}
		for _, u := range ch.Users {
			if u != user {
				recipients = append(recipients, u)
			}
		}
	}
	userID := user.ID()
	s.Unlock()

	// Local only: radio stations drop QUIT, so transmitting it wastes airtime.
	for _, recipient := range uniqueUsers(recipients) {
		fmt.Fprintf(recipient, ":%s QUIT :%s\r\n", userID, reason)
	}
}

func (s *Server) topic(user *User, channel string) {
	s.Lock()
	defer s.Unlock()
	// TODO: Figure out a way to share topics
	// When topic is set, might have to broadcast out something like
	// :<user.ID()> TOPIC <channel> <topic>
	ch, ok := s.Channels[channelKey(channel)]
	if !ok {
		s.reply(user, ERR_NOSUCHCHANNEL, user.Nick, channel, "no such channel")
		return
	}

	if ch.Topic == "" {
		s.reply(user, RPL_NOTOPIC, user.Nick, ch.Name, "No topic is set")
	} else {
		s.reply(user, RPL_TOPIC, user.Nick, ch.Name, ch.Topic)
		s.reply(user, RPL_TOPICWHOTIME, user.Nick, ch.Name, ch.TopicWho, strconv.Itoa(int(ch.TopicTime.Unix())))
	}
}

func (s *Server) listChannels(user *User) {
	s.Lock()
	channels := make([]*Channel, 0, len(s.Channels))
	for _, ch := range s.Channels {
		channels = append(channels, ch)
	}
	s.Unlock()

	// LIST filters are intentionally ignored for now.
	s.reply(user, RPL_LISTSTART, user.Nick, "Channel", "Users Name")
	for _, ch := range channels {
		s.reply(user, RPL_LIST, user.Nick, ch.Name, strconv.Itoa(len(ch.Users)), ch.Topic)
	}
	s.reply(user, RPL_LISTEND, user.Nick, "End of /LIST")
}

func (s *Server) whois(user *User, nickList string) {
	for _, nick := range strings.Split(nickList, ",") {
		u := s.Nick(nick)
		if u == nil {
			s.reply(user, ERR_NOSUCHNICK, user.Nick, nick, "No such nick")
			continue
		}
		s.reply(user, RPL_WHOISUSER, user.Nick, u.Nick, u.Callsign, "*", u.RealName)
	}
	s.reply(user, RPL_ENDOFWHOIS, user.Nick, nickList, "End of /WHOIS list")
}

func (s *Server) setTopic(user *User, ch *Channel, topic string) {
	if ch == nil {
		return
	}
	s.Lock()

	ch.Topic = topic
	ch.TopicWho = user.Nick
	ch.TopicTime = time.Now()

	recipients := make([]*User, 0, len(ch.Users))
	for _, u := range ch.Users {
		recipients = append(recipients, u)
	}
	chName := ch.Name
	userID := user.ID()
	transmit := user.Local() && s.currentTNC() != nil
	s.Unlock()

	for _, recipient := range recipients {
		fmt.Fprintf(recipient, ":%s TOPIC %s :%s\r\n", userID, chName, topic)
	}

	// also push out topic change
	if transmit {
		s.transmit(":%s TOPIC %s :%s", userID, chName, topic)
	}
}
