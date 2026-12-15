package main

import (
	"fmt"
	"sync"
	"time"
)

type msgRate struct {
	count int
	reset time.Time
}

// Client represents an active WebSocket connection with presence metadata.
type Client struct {
	conn           *safeConn
	UID            string
	DisplayName    string
	AvatarColor    string
	StreakDays     int
	Translation    string
	Book           string
	Chapter        int
	Verse          int
	CharIndex      int
	WPM            int
	IsSpectator    bool
	VerseStartTime time.Time

	rateMu sync.Mutex
	rates  map[string]msgRate

	sendMu     sync.Mutex
	send       chan Message
	sendClosed bool
}

func (c *Client) startWriter() {
	if c == nil || c.conn == nil || c.conn.conn == nil {
		return
	}
	c.sendMu.Lock()
	if c.send != nil || c.sendClosed {
		c.sendMu.Unlock()
		return
	}
	ch := make(chan Message, 64)
	c.send = ch
	c.sendMu.Unlock()

	go func() {
		for msg := range ch {
			if err := c.conn.WriteJSON(msg); err != nil {
				_ = c.conn.Close()
				return
			}
		}
	}()
}

func (c *Client) enqueue(msg Message) {
	if c == nil {
		return
	}
	c.sendMu.Lock()
	ch := c.send
	closed := c.sendClosed
	if !closed && ch != nil {
		select {
		case ch <- msg:
		default:
			// Drop broadcast frame for slow/stalled consumer instead of head-of-line blocking Hub
		}
		c.sendMu.Unlock()
		return
	}
	c.sendMu.Unlock()
	if !closed && c.conn != nil {
		_ = c.conn.WriteJSON(msg)
	}
}

func (c *Client) closeSend() {
	if c == nil {
		return
	}
	c.sendMu.Lock()
	if !c.sendClosed {
		c.sendClosed = true
		if c.send != nil {
			close(c.send)
			c.send = nil
		}
	}
	c.sendMu.Unlock()
}

func (c *Client) allowMsg(kind string, limit int, window time.Duration) bool {
	if c == nil {
		return false
	}
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	if c.rates == nil {
		c.rates = make(map[string]msgRate)
	}
	now := time.Now()
	r := c.rates[kind]
	if now.After(r.reset) {
		r = msgRate{count: 0, reset: now.Add(window)}
	}
	if r.count >= limit {
		c.rates[kind] = r
		return false
	}
	r.count++
	c.rates[kind] = r
	return true
}

// Hub maintains active client connections, broadcasts presence, ghost cursors, and chat messages.
type Hub struct {
	clients    map[*Client]bool
	register   chan *Client
	unregister chan *Client
	stopChan   chan struct{}
	stopOnce   sync.Once
	mu         sync.RWMutex
}

var globalHub *Hub

func newHub() *Hub {
	return &Hub{
		clients:    make(map[*Client]bool),
		register:   make(chan *Client, 32),
		unregister: make(chan *Client, 32),
		stopChan:   make(chan struct{}),
	}
}

func (h *Hub) Stop() {
	if h == nil {
		return
	}
	h.stopOnce.Do(func() {
		close(h.stopChan)
	})
}

func (h *Hub) run() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-h.stopChan:
			h.mu.Lock()
			for c := range h.clients {
				c.closeSend()
				delete(h.clients, c)
			}
			h.mu.Unlock()
			return

		case client := <-h.register:
			client.startWriter()
			h.mu.Lock()
			h.clients[client] = true
			h.mu.Unlock()
			h.broadcastCrowdMetrics()

		case client := <-h.unregister:
			h.mu.Lock()
			var prevTrans, prevBook string
			var prevCh, prevV int
			if _, ok := h.clients[client]; ok {
				prevTrans, prevBook, prevCh, prevV = client.Translation, client.Book, client.Chapter, client.Verse
				delete(h.clients, client)
			}
			h.mu.Unlock()
			client.closeSend()
			if prevBook != "" {
				h.sendVerseTypersCount(prevTrans, prevBook, prevCh, prevV)
			}
			h.broadcastCrowdMetrics()

		case <-ticker.C:
			h.broadcastCrowdMetrics()
		}
	}
}

func (h *Hub) Register(c *Client) {
	select {
	case h.register <- c:
	case <-h.stopChan:
	}
}

func (h *Hub) Unregister(c *Client) {
	select {
	case h.unregister <- c:
	case <-h.stopChan:
		c.closeSend()
	}
}

func (h *Hub) UpdateClientIdentity(c *Client, displayName, color string, streakDays int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.DisplayName = displayName
	c.AvatarColor = color
	c.StreakDays = streakDays
}

func (h *Hub) UpdateClientAccount(c *Client, uid, displayName, color string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.UID = uid
	c.DisplayName = displayName
	c.AvatarColor = color
}

func (h *Hub) SetClientStreak(c *Client, streakDays int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.StreakDays = streakDays
}

func (h *Hub) SetClientTranslation(c *Client, trans string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.Translation = trans
}

func (h *Hub) ToggleClientSpectator(c *Client) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.IsSpectator = !c.IsSpectator
	return c.IsSpectator
}

func (h *Hub) SetClientVerseStartTime(c *Client, t time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.VerseStartTime = t
}

func (h *Hub) GetClientProfile(c *Client) (displayName, avatarColor string, streakDays int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return c.DisplayName, c.AvatarColor, c.StreakDays
}

func (h *Hub) GetClientLocation(c *Client) (trans, book string, chapter, verse int) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return c.Translation, c.Book, c.Chapter, c.Verse
}

func (h *Hub) UpdateClientLocation(c *Client, trans, book string, chapter, verse int) {
	h.mu.Lock()
	prevTrans, prevBook, prevCh, prevV := c.Translation, c.Book, c.Chapter, c.Verse
	c.Translation = trans
	c.Book = book
	c.Chapter = chapter
	c.Verse = verse
	c.CharIndex = 0
	h.mu.Unlock()

	if prevBook != "" && (prevTrans != trans || prevBook != book || prevCh != chapter || prevV != verse) {
		h.sendVerseTypersCount(prevTrans, prevBook, prevCh, prevV)
	}
	h.sendVerseTypersCount(trans, book, chapter, verse)
}

func (h *Hub) UpdateCursor(c *Client, charIndex, wpm int) {
	h.mu.Lock()
	c.CharIndex = charIndex
	c.WPM = wpm
	trans := c.Translation
	book := c.Book
	chapter := c.Chapter
	verse := c.Verse
	uid := c.UID
	displayName := c.DisplayName
	color := c.AvatarColor

	// Find peers on same passage to send ghost cursor
	var peers []*Client
	for peer := range h.clients {
		if peer != c && peer.Translation == trans && peer.Book == book && peer.Chapter == chapter && peer.Verse == verse {
			peers = append(peers, peer)
		}
	}
	h.mu.Unlock()

	ghostMsg := Message{
		Type: "ghost_cursor",
		Ghost: &GhostCursor{
			UID:         uid,
			DisplayName: displayName,
			AvatarColor: color,
			CharIndex:   charIndex,
			WPM:         wpm,
		},
	}

	for _, peer := range peers {
		peer.enqueue(ghostMsg)
	}
}

func (h *Hub) broadcastAll(out Message) {
	h.mu.RLock()
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.enqueue(out)
	}
}

func (h *Hub) broadcastToVerse(trans, book string, chapter, verse int, out Message) {
	h.mu.RLock()
	var peers []*Client
	for peer := range h.clients {
		if peer.Translation == trans && peer.Book == book && peer.Chapter == chapter && peer.Verse == verse {
			peers = append(peers, peer)
		}
	}
	h.mu.RUnlock()

	for _, peer := range peers {
		peer.enqueue(out)
	}
}

func (h *Hub) BroadcastAngelCursor(trans, book string, chapter, verse int, ghost GhostCursor) {
	h.broadcastToVerse(trans, book, chapter, verse, Message{
		Type:  "ghost_cursor",
		Ghost: &ghost,
	})
}

func (h *Hub) BroadcastDemonCursor(trans, book string, chapter, verse int, ghost GhostCursor) {
	h.broadcastToVerse(trans, book, chapter, verse, Message{
		Type:  "ghost_cursor",
		Ghost: &ghost,
	})
}

func (h *Hub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

func (h *Hub) IsUserConnected(uid string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		if c.UID == uid {
			return true
		}
	}
	return false
}

func (h *Hub) SendToUID(uid string, msg Message) {
	h.mu.RLock()
	var targets []*Client
	for c := range h.clients {
		if c.UID == uid {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()

	for _, c := range targets {
		c.enqueue(msg)
	}
}

func (h *Hub) sendVerseTypersCount(trans, book string, chapter, verse int) {
	h.mu.RLock()
	var peers []*Client
	count := 0
	for peer := range h.clients {
		if peer.Translation == trans && peer.Book == book && peer.Chapter == chapter && peer.Verse == verse {
			count++
			peers = append(peers, peer)
		}
	}
	h.mu.RUnlock()

	msg := Message{
		Type:        "typers_on_verse",
		TypersCount: count,
		Book:        book,
	}
	for _, peer := range peers {
		peer.enqueue(msg)
	}
}

func (h *Hub) broadcastCrowdMetrics() {
	h.mu.RLock()
	totalOnline := len(h.clients)
	typersByBook := make(map[string]int)
	for c := range h.clients {
		if c.Book != "" {
			typersByBook[c.Book]++
		}
	}
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	// Get trending book
	trendingBook := "Genesis"
	maxCount := 0
	for b, count := range typersByBook {
		if count > maxCount || (count == maxCount && b < trendingBook) {
			maxCount = count
			trendingBook = b
		}
	}

	metrics := &CrowdMetrics{
		ActiveTypers: totalOnline,
		TypersByBook: typersByBook,
		TrendingBook: trendingBook,
	}

	msg := Message{
		Type:    "crowd_metrics",
		Metrics: metrics,
	}

	for _, c := range targets {
		c.enqueue(msg)
	}
}

func (h *Hub) BroadcastChatMessage(msg ChatMessage) {
	h.mu.RLock()
	targets := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		if msg.Channel == "global" || c.Book == msg.Channel {
			targets = append(targets, c)
		}
	}
	h.mu.RUnlock()

	out := Message{
		Type:        "chat_message",
		ChatMessage: &msg,
	}
	for _, c := range targets {
		c.enqueue(out)
	}
}

func (h *Hub) BroadcastCommentAdded(comment VerseComment) {
	h.broadcastToVerse(comment.Translation, comment.BookName, comment.Chapter, comment.Verse, Message{
		Type:    "comment_added",
		Comment: &comment,
	})
}

func (h *Hub) BroadcastBossRaidUpdate(raid BossRaid, hit *BossConqueror) {
	h.broadcastAll(Message{
		Type:     "boss_raid_update",
		BossRaid: &raid,
		BossHit:  hit,
	})
}

func (h *Hub) HasClientsOnVerse(trans, book string, chapter, verse int) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for peer := range h.clients {
		if peer.Translation == trans && peer.Book == book && peer.Chapter == chapter && peer.Verse == verse {
			return true
		}
	}
	return false
}

func (h *Hub) GetActivePlayerOnVerse(trans, book string, chapter, verse int) (charIndex int, wpm int, ok bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for peer := range h.clients {
		if !peer.IsSpectator && peer.Translation == trans && peer.Book == book && peer.Chapter == chapter && peer.Verse == verse {
			return peer.CharIndex, peer.WPM, true
		}
	}
	return 0, 0, false
}

func (h *Hub) GetClientStatusOnVerse(uid, trans, book string, chapter, verse int) (charIndex int, wpm int, onVerse bool) {
	if uid == "" {
		return 0, 0, false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for peer := range h.clients {
		if peer.UID == uid && (peer.Translation == trans || trans == "") && peer.Book == book && peer.Chapter == chapter && peer.Verse == verse {
			return peer.CharIndex, peer.WPM, true
		}
	}
	return 0, 0, false
}

func (h *Hub) BroadcastWildDemonsList(demons []WildDemon) {
	maxDemons := 666
	if dm := getGlobalDemonManager(); dm != nil {
		maxDemons = dm.GetMaxWildDemons()
	}
	activeCount := len(demons)
	sanctPct := 100
	if activeCount > 0 {
		sanctPct = int((1.0 - float64(activeCount)/float64(max(1, maxDemons))) * 100)
		if sanctPct < 0 {
			sanctPct = 0
		}
	}

	h.broadcastAll(Message{
		Type:           "wild_demons_list_update",
		WildDemons:     demons,
		ActiveDemons:   activeCount,
		MaxDemons:      maxDemons,
		Sanctification: sanctPct,
	})
}

func (h *Hub) BroadcastSwarmEvent(eventText string, activeDemons, maxDemons, sanctification int) {
	h.broadcastAll(Message{
		Type:           "swarm_event",
		SwarmEvent:     eventText,
		ActiveDemons:   activeDemons,
		MaxDemons:      maxDemons,
		Sanctification: sanctification,
	})
}

func (h *Hub) BroadcastMichaelSlay(trans, book string, chapter, verse int, demon WildDemon, content string) {
	h.broadcastAll(Message{
		Type:        "michael_slay",
		Content:     content,
		WildDemon:   &demon,
		Book:        book,
		Translation: trans,
	})
}

func (h *Hub) BroadcastDemonEscaped(trans, book string, chapter, verse int, demon WildDemon, nextVerse Verse) {
	content := fmt.Sprintf("%s %s completed %s %d:%d before being slain and prowled onto %s %d:%d!", demon.Icon, demon.Name, book, chapter, verse, nextVerse.BookName, nextVerse.Chapter, nextVerse.Verse)
	msg := Message{
		Type:        "wild_demon_escaped",
		Content:     content,
		WildDemon:   &demon,
		Verse:       &nextVerse,
		Book:        book,
		Translation: trans,
	}
	h.mu.RLock()
	targets := make([]*Client, 0, 2)
	for peer := range h.clients {
		if peer.Translation == trans && ((peer.Book == book && peer.Chapter == chapter && peer.Verse == verse) || (peer.Book == nextVerse.BookName && peer.Chapter == nextVerse.Chapter && peer.Verse == nextVerse.Verse)) {
			targets = append(targets, peer)
		}
	}
	h.mu.RUnlock()
	for _, peer := range targets {
		peer.enqueue(msg)
	}
}
