// Command seed creates one demo account filled with a few months of realistic
// student spending, for screenshots and demos.
//
//	cd backend
//	go run ./cmd/seed
//
// It only ever adds: it registers a new account and writes into that account's
// own workspace. If the email is already taken it stops without changing
// anything. No existing row is read for display, updated or deleted.
//
// Everything goes through the same HTTP handlers the app uses (in memory, no
// port, no background jobs), so validation and balances behave exactly as when
// a person types the entries.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"time"

	"receh/internal/app"
	"receh/internal/config"
	"receh/internal/repository/mysql"
	"receh/internal/usecase"

	"golang.org/x/crypto/bcrypt"
)

// The demo account. Local demo data only: never use this password on a server.
const (
	demoName     = "Dimas Pratama"
	demoEmail    = "dimas.demo@receh.local"
	demoPassword = "AnakKos-Demo-2026"
)

// historyMonths is how many months are filled, counting the current one.
const historyMonths = 6

func main() {
	name := flag.String("name", demoName, "nama akun demo")
	email := flag.String("email", demoEmail, "email akun demo")
	password := flag.String("password", demoPassword, "sandi akun demo")
	flag.Parse()
	log.SetOutput(io.Discard) // The request log would only be noise here.
	if err := run(*name, *email, *password); err != nil {
		fmt.Fprintln(os.Stderr, "seed gagal:", err)
		os.Exit(1)
	}
}

func run(name, email, password string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.CookieSecure {
		return fmt.Errorf("COOKIE_SECURE=true menandakan server produksi; seeder hanya untuk lokal")
	}
	db, err := mysql.Open(cfg.DBDSN, mysql.Options{MaxOpenConns: 4})
	if err != nil {
		return err
	}
	defer db.Close()

	clock := usecase.RealClock{Loc: cfg.Location}
	a, err := app.New(app.Params{DB: db, Clock: clock, BcryptCost: bcrypt.DefaultCost + 2})
	if err != nil {
		return err
	}
	defer a.Close()

	c := &client{h: a.Handler}
	if err := c.call("POST", "/api/auth/register", obj{"name": name, "email": email, "password": password}, nil); err != nil {
		return fmt.Errorf("tidak bisa membuat akun %s (sudah pernah di-seed? pakai -email lain): %w", email, err)
	}

	today, err := time.ParseInLocation("2006-01-02", clock.Today(), cfg.Location)
	if err != nil {  
		return err
	}
	s := &seeder{c: c, rng: rand.New(rand.NewPCG(2026, 11)), today: today}
	if err := s.seed(); err != nil {
		return fmt.Errorf("akun %s sudah dibuat tetapi datanya belum lengkap: %w", email, err)
	}

	fmt.Printf("Akun demo siap: %s <%s>\n", name, email)
	fmt.Println("Sandi: lihat konstanta demoPassword di backend/cmd/seed/main.go (atau nilai -password).")
	fmt.Printf("%d transaksi dan %d transfer dari %s sampai %s.\n", s.txCount, s.transferCount,
		s.start().Format("2006-01-02"), today.Format("2006-01-02"))
	for _, w := range s.order {
		fmt.Printf("  %-9s Rp %d\n", w, s.balance[w])
	}
	return nil
}

// ---- In-memory API client ------------------------------------------------------

type obj map[string]any

type client struct {
	h       http.Handler
	cookies []*http.Cookie
}

func (c *client) call(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, r)
	req.Header.Set("User-Agent", "receh-seeder")
	req.RemoteAddr = "127.0.0.1:50000"
	for _, k := range c.cookies {
		req.AddCookie(k)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	res := rec.Result()
	defer res.Body.Close()
	if set := res.Cookies(); len(set) > 0 {
		c.cookies = set
	}
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(res.Body)
		return fmt.Errorf("%s %s: %d %s", method, path, res.StatusCode, bytes.TrimSpace(msg))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// ---- The story: a student living in a kos ------------------------------------

type seeder struct {
	c                      *client
	rng                    *rand.Rand
	today                  time.Time
	wallets                map[string]int64
	balance                map[string]int64
	order                  []string
	categories             map[string]int64
	monthSpend             map[string]int64 // current month, per category
	txCount, transferCount int
	err                    error // the first failure; later steps do nothing
}

func (s *seeder) start() time.Time {
	return time.Date(s.today.Year(), s.today.Month()-historyMonths+1, 1, 0, 0, 0, 0, s.today.Location())
}

func (s *seeder) post(path string, body, out any) {
	if s.err == nil {
		s.err = s.c.call("POST", path, body, out)
	}
}

type created struct {
	ID int64 `json:"id"`
}

func (s *seeder) wallet(name, typ, color string, opening int64) {
	var w created
	s.post("/api/wallets", obj{"name": name, "type": typ, "color": color, "balance": opening}, &w)
	s.wallets[name], s.balance[name] = w.ID, opening
	s.order = append(s.order, name)
}

func (s *seeder) setupCategories() {
	var list []struct {
		ID         int64
		Name, Type string
	}
	if s.err == nil {
		s.err = s.c.call("GET", "/api/categories", nil, &list)
	}
	for _, c := range list {
		s.categories[c.Type+":"+c.Name] = c.ID
	}
	for _, extra := range []struct{ name, color string }{{"Kos", "c6"}, {"Laundry", "c5"}} {
		var c created
		s.post("/api/categories", obj{"name": extra.name, "type": "expense", "color": extra.color}, &c)
		s.categories["expense:"+extra.name] = c.ID
	}
}

func (s *seeder) category(typ, name string) int64 {
	id, ok := s.categories[typ+":"+name]
	if !ok && s.err == nil {
		s.err = fmt.Errorf("kategori %s %q tidak ada", typ, name)
	}
	return id
}

func (s *seeder) transfer(day time.Time, from, to string, amount, fee int64, note string) {
	s.post("/api/transfers", obj{"fromWalletId": s.wallets[from], "toWalletId": s.wallets[to],
		"amount": amount, "fee": fee, "note": note, "occurredOn": day.Format("2006-01-02")}, nil)
	s.balance[from] -= amount + fee
	s.balance[to] += amount
	s.transferCount++
}

func (s *seeder) income(day time.Time, wallet, category, name string, amount int64) {
	s.post("/api/transactions", obj{"walletId": s.wallets[wallet], "categoryId": s.category("income", category),
		"type": "income", "name": name, "amount": amount, "occurredOn": day.Format("2006-01-02")}, nil)
	s.balance[wallet] += amount
	s.txCount++
}

// spend records an expense, first topping the wallet up from BCA when it runs
// short, the way a person would.
func (s *seeder) spend(day time.Time, wallet, category, name string, amount int64) {
	if s.balance[wallet] < amount+10_000 {
		switch wallet {
		case "Tunai":
			s.transfer(day, "BCA", "Tunai", 200_000, 0, "Tarik tunai di ATM")
		case "GoPay", "DANA":
			s.transfer(day, "BCA", wallet, 100_000, 1_000, "Top up "+wallet)
		}
	}
	s.post("/api/transactions", obj{"walletId": s.wallets[wallet], "categoryId": s.category("expense", category),
		"type": "expense", "name": name, "amount": amount, "occurredOn": day.Format("2006-01-02")}, nil)
	s.balance[wallet] -= amount
	s.txCount++
	if day.Year() == s.today.Year() && day.Month() == s.today.Month() {
		s.monthSpend[category] += amount
	}
}

type item struct {
	name   string
	lo, hi int64
}

func (s *seeder) chance(p float64) bool { return s.rng.Float64() < p }

// price is a random amount between lo and hi, rounded to Rp 500.
func (s *seeder) price(lo, hi int64) int64 {
	return lo + s.rng.Int64N((hi-lo)/500+1)*500
}

func (s *seeder) pick(items []item) (string, int64) {
	it := items[s.rng.IntN(len(items))]
	return it.name, s.price(it.lo, it.hi)
}

func (s *seeder) cashOr(other string) string {
	if s.chance(0.6) {
		return "Tunai"
	}
	return other
}

var (
	breakfasts = []item{{"Sarapan nasi uduk", 8_000, 12_000}, {"Bubur ayam", 9_000, 13_000}, {"Indomie telur di burjo", 9_000, 12_000}, {"Roti dan susu", 8_000, 14_000}}
	meals      = []item{{"Nasi warteg", 11_000, 17_000}, {"Ayam geprek", 13_000, 18_000}, {"Nasi goreng depan kos", 13_000, 16_000}, {"Mie ayam", 11_000, 15_000},
		{"Soto ayam", 12_000, 16_000}, {"Pecel lele", 14_000, 20_000}, {"Nasi padang", 15_000, 23_000}, {"Bakso", 12_000, 18_000}, {"Makan di kantin kampus", 10_000, 16_000}}
	drinks    = []item{{"Es teh", 3_000, 5_000}, {"Kopi susu", 15_000, 22_000}, {"Es jeruk", 5_000, 7_000}, {"Isi ulang galon", 6_000, 7_000}, {"Thai tea", 8_000, 13_000}}
	campus    = []item{{"Fotokopi modul", 5_000, 18_000}, {"Print laporan praktikum", 4_000, 15_000}, {"Alat tulis", 7_000, 25_000}, {"Jilid makalah", 8_000, 15_000}, {"Iuran angkatan", 10_000, 25_000}}
	fun       = []item{{"Nonton bioskop", 35_000, 50_000}, {"Nongkrong di kafe", 22_000, 45_000}, {"Patungan futsal", 15_000, 30_000}, {"Top up game", 15_000, 30_000}}
	household = []item{{"Sabun dan sampo", 18_000, 42_000}, {"Deterjen dan pewangi", 12_000, 25_000}, {"Obat flu", 8_000, 20_000}, {"Kado ulang tahun teman", 30_000, 60_000}, {"Camilan di minimarket", 12_000, 30_000}}
)

func (s *seeder) day(d time.Time) {
	dom, weekday := d.Day(), d.Weekday()
	// Money in: allowance on the 1st, tutoring on some weekends, a design job now and then.
	if dom == 1 {
		s.income(d, "BCA", "Uang Saku", "Kiriman orang tua", 1_850_000)
		s.spend(d, "BCA", "Kos", "Bayar kos", 600_000)
	}
	if dom == 10 && d.Month() == time.September {
		s.income(d, "BCA", "Beasiswa", "Beasiswa prestasi", 1_200_000)
	}
	if weekday == time.Sunday && (dom <= 7 || (dom > 14 && dom <= 28)) {
		s.income(d, s.cashOr("DANA"), "Kerja Sambilan", "Honor les privat", s.price(100_000, 150_000))
	}
	if dom == 18 && int(d.Month())%2 == 1 {
		s.income(d, "BCA", "Freelance", "Desain poster acara", s.price(200_000, 350_000))
	}

	// Monthly bills.
	switch dom {
	case 3:
		s.spend(d, "GoPay", "Pulsa & Internet", "Paket internet bulanan", s.price(75_000, 90_000))
	case 5:
		s.spend(d, "GoPay", "Langganan", "Spotify Premium", 29_990)
	case 8, 23:
		s.spend(d, "DANA", "Listrik", "Token listrik kamar", 50_000)
	case 12:
		s.spend(d, "BCA", "Langganan", "Penyimpanan Google One", 26_900)
	case 25:
		if s.balance["BCA"] > 900_000 {
			s.transfer(d, "BCA", "SeaBank", s.price(25, 45)*10_000, 0, "Sisihkan tabungan")
		}
	}

	// Daily life.
	if s.chance(0.35) {
		name, amount := s.pick(breakfasts)
		s.spend(d, "Tunai", "Makan", name, amount)
	}
	if s.chance(0.92) {
		name, amount := s.pick(meals)
		s.spend(d, s.cashOr("GoPay"), "Makan", name, amount)
	}
	if s.chance(0.45) {
		name, amount := s.pick(meals)
		s.spend(d, s.cashOr("DANA"), "Makan", name, amount)
	}
	if s.chance(0.4) {
		name, amount := s.pick(drinks)
		s.spend(d, s.cashOr("GoPay"), "Minum", name, amount)
	}
	switch {
	case weekday == time.Monday || (weekday == time.Friday && s.chance(0.4)):
		s.spend(d, "Tunai", "Transportasi", "Bensin Pertalite", s.price(20_000, 30_000))
	case weekday != time.Saturday && weekday != time.Sunday && s.chance(0.25):
		s.spend(d, "Tunai", "Transportasi", "Parkir kampus", 2_000)
	case s.chance(0.04):
		s.spend(d, "GoPay", "Transportasi", "Ojek online", s.price(12_000, 24_000))
	}
	if weekday != time.Saturday && weekday != time.Sunday && s.chance(0.18) {
		name, amount := s.pick(campus)
		s.spend(d, "Tunai", "Kuliah", name, amount)
	}
	if weekday == time.Saturday && s.chance(0.7) {
		s.spend(d, "Tunai", "Laundry", "Laundry kiloan", s.price(18_000, 28_000))
	}
	if (weekday == time.Saturday || weekday == time.Sunday) && s.chance(0.3) {
		name, amount := s.pick(fun)
		s.spend(d, s.cashOr("GoPay"), "Hiburan", name, amount)
	}
	if s.chance(0.09) {
		name, amount := s.pick(household)
		s.spend(d, s.cashOr("DANA"), "Lainnya", name, amount)
	}
}

// budget sets a cap so this month's spending sits at about the wanted share.
func (s *seeder) budget(category string, used float64) {
	amount := max(int64(math.Round(float64(s.monthSpend[category])/used/10_000))*10_000, 50_000)
	s.post("/api/budgets", obj{"categoryId": s.category("expense", category), "amount": amount}, nil)
}

func (s *seeder) goal(name string, target int64, deadline, color, wallet string, deposits map[string]int64) {
	body := obj{"name": name, "targetAmount": target, "deadline": deadline, "color": color}
	if wallet != "" {
		body["walletId"] = s.wallets[wallet]
	}
	var g created
	s.post("/api/goals", body, &g)
	days := make([]string, 0, len(deposits))
	for d := range deposits {
		days = append(days, d)
	}
	sort.Strings(days)
	for _, d := range days {
		s.post(fmt.Sprintf("/api/goals/%d/contributions", g.ID),
			obj{"amount": deposits[d], "note": "Nabung", "occurredOn": d}, nil)
	}
}

func (s *seeder) seed() error {
	s.wallets, s.balance = map[string]int64{}, map[string]int64{}
	s.categories, s.monthSpend = map[string]int64{}, map[string]int64{}
	s.setupCategories()
	s.wallet("BCA", "bank", "c1", 950_000)
	s.wallet("GoPay", "ewallet", "c3", 85_000)
	s.wallet("DANA", "ewallet", "c7", 60_000)
	s.wallet("Tunai", "cash", "c4", 150_000)
	s.wallet("SeaBank", "bank", "c2", 500_000)

	for d := s.start(); !d.After(s.today) && s.err == nil; d = d.AddDate(0, 0, 1) {
		s.day(d)
	}

	s.budget("Makan", 0.84)
	s.budget("Minum", 0.93)
	s.budget("Transportasi", 0.68)
	s.budget("Hiburan", 0.55)
	s.budget("Kuliah", 0.47)

	// Deadlines and deposit dates are relative to today so the demo stays current.
	on := func(months, day int) string {
		return time.Date(s.today.Year(), s.today.Month()+time.Month(months), day, 0, 0, 0, 0, s.today.Location()).Format("2006-01-02")
	}
	s.goal("Dana darurat", 5_000_000, on(7, 1), "c2", "SeaBank", nil)
	s.goal("Laptop baru", 7_500_000, on(9, 1), "c1", "", map[string]int64{
		on(-4, 6): 400_000, on(-3, 12): 550_000, on(-2, 7): 450_000, on(-1, 9): 600_000, on(0, 4): 500_000,
	})
	s.goal("Tiket pulang liburan", 450_000, on(1, 15), "c5", "", map[string]int64{
		on(-2, 15): 150_000, on(-1, 16): 150_000, on(0, 2): 150_000,
	})

	// Routines start next month, so nothing posts on its own while seeding.
	for _, r := range []struct {
		name, category, wallet string
		amount                 int64
		day                    int
	}{
		{"Bayar kos", "Kos", "BCA", 600_000, 1},
		{"Paket internet", "Pulsa & Internet", "GoPay", 85_000, 3},
		{"Spotify Premium", "Langganan", "GoPay", 29_990, 5},
	} {
		s.post("/api/recurring", obj{"walletId": s.wallets[r.wallet], "categoryId": s.category("expense", r.category),
			"type": "expense", "name": r.name, "amount": r.amount, "frequency": "monthly", "startOn": on(1, r.day)}, nil)
	}
	return s.err
}
