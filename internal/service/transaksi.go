package service

// Transaksi: pratinjau (tombol Hitung), checkout, pembatalan.
//action buat dari ui nya
import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"seduhpoint/internal/config"
	"seduhpoint/internal/model"
	"seduhpoint/internal/repository"
)

type TransaksiService struct { //tempat sementara / component bussiness logic yang di inject dari main go, bagian yang ngurus urusan traksaksi
	DB         *sql.DB
	Repo       *repository.TransaksiRepo
	PromoRepo  *repository.PromoRepo
	PoinRepo   *repository.PoinRepo
	ProdukRepo *repository.ProdukRepo
	MemberRepo *repository.MemberRepo
	Tingkat    *PoinService
	Sekarang   func() time.Time // bisa diganti saat test; default waktu WIB sekarang
}

type PermintaanCheckout struct { //formulir pesanan, nanti dikirim ke handler isinya keterangna yang dibutukan untuk dihitung 1 transkasi
	CabangID    int
	PenggunaID  int
	MemberID    int         // 0 = non-member
	Qty         map[int]int // produk_id -> jumlah
	KodeVoucher string
	PoinDiminta int
	Token       string // anti submit ganda
}

// Pratinjau: hasil hitung + data pendukung untuk ditampilkan di halaman kasir.
type Pratinjau struct { // ada request service ditampilin
	Hasil   Hasil
	Items   []Item
	Member  *model.Member
	Catatan []string        // info untuk kasir, mis. "Belanja Rp9.000 lagi untuk Hemat sore"
	Label   map[int]string  // produk_id -> label promo di kartu menu
	Promo   []model.Promo   // promo yang berlaku saat ini di cabang
	voucher *model.Promo    // voucher terpakai (untuk checkout)
	lot     []model.PoinLot // lot terkunci (untuk checkout)
}

func (s *TransaksiService) sekarang() time.Time {
	if s.Sekarang != nil {
		return s.Sekarang()
	}
	return time.Now().In(config.WIB)
}

//ngasih fungsi buat ngasih waktu sekarang di transaksi

// lebih ke admin buat promo ada list yang aktif , "tampilan promo"
// ngubah promo yang diubah dari admin ke bentuk siap hitung,
// admin mbuat promo ke database terus masuk ke siap hitung
func keAktif(p model.Promo) PromoAktif {
	a := PromoAktif{ID: p.ID, Nama: p.Nama, Jenis: p.Jenis, Persen: p.NilaiPersen.Int64, Nominal: p.NilaiNominal.Int64,
		MinBelanja: p.MinBelanja.Int64, ProdukTarget: map[int]bool{}, KategoriTarget: map[int]bool{}}
	for _, id := range p.ProdukIDs {
		a.ProdukTarget[id] = true
	}
	for _, id := range p.KategoriIDs {
		a.KategoriTarget[id] = true
	}
	return a
}

// PromoSaatIni: promo yang berlaku di cabang pada tanggal & jam (WIB) sekarang.
//
//	patokannya tanggal sama jam sekarang, sama disesuaikan sama cabang
func (s *TransaksiService) PromoSaatIni(ctx context.Context, cabangID int) ([]model.Promo, error) {
	now := s.sekarang()
	semua, err := s.PromoRepo.BerlakuUntuk(ctx, cabangID, now)
	if err != nil {
		return nil, err
	}
	var hasil []model.Promo
	for _, p := range semua {
		if PromoBerlaku(now, p.TglMulai, p.TglSelesai, p.JamMulai.String, p.JamSelesai.String, p.CabangIDs, cabangID) {
			hasil = append(hasil, p)
		}
	}
	return hasil, nil
}

// siapkan membangun Input mesin hitung dari permintaan kasir. Di dalam checkout (kunci = true)
// voucher dan lot poin dikunci dengan SELECT ... FOR UPDATE.
// sebuah fungsi yang nyiapin inputan dari mesin hitung dalem nya ada item member dan point voucher potongan hagra, pratinjau yang menghitung total item, checkout
// semua digabung jadi fungsi yang namanya siapkan
func (s *TransaksiService) siapkan(ctx context.Context, q repository.Querier, p PermintaanCheckout, kunci bool) (Pratinjau, error) {
	var pr Pratinjau
	var err error
	if pr.Promo, err = s.PromoSaatIni(ctx, p.CabangID); err != nil {
		return pr, err
	}

	// Item: harga & kategori selalu dari database.
	var ids []int
	for id, n := range p.Qty {
		if n > 0 {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)
	produk, err := s.ProdukRepo.DijualByID(ctx, ids)
	if err != nil {
		return pr, err
	}
	for _, id := range ids {
		if pd, ok := produk[id]; ok {
			pr.Items = append(pr.Items, Item{ProdukID: id, KategoriID: pd.KategoriID, Nama: pd.Nama, Harga: pd.Harga, Qty: p.Qty[id]})
		}
	}

	in := Input{Items: pr.Items}
	var daftarMin []model.Promo
	for _, pm := range pr.Promo {
		switch pm.Jenis {
		case JenisDiskon:
			in.PromoProduk = append(in.PromoProduk, keAktif(pm))
		case JenisB2G1:
			in.PromoProduk = append(in.PromoProduk, keAktif(pm))
		case JenisMinBelanja:
			daftarMin = append(daftarMin, pm)
		}
	}

	// Member & poin
	if p.MemberID > 0 {
		m, err := s.MemberRepo.CariByID(ctx, p.MemberID)
		if err != nil {
			return pr, salah("member", "Member tidak ditemukan")
		}
		pr.Member = &m
		in.IsMember, in.IsGold, in.SaldoPoin = true, m.Tingkat == "GOLD", m.PoinAktif
		if kunci {
			if pr.lot, err = s.PoinRepo.LotAktifFIFO(ctx, q, m.ID, s.sekarang()); err != nil {
				return pr, err
			}
			in.SaldoPoin = 0
			for _, l := range pr.lot {
				in.SaldoPoin += l.PoinSisa
			}
		}
		in.PoinDiminta = p.PoinDiminta
	}

	// Voucher: ada, aktif, berlaku di cabang & jam ini, kuota masih ada.
	if kode := strings.ToUpper(strings.TrimSpace(p.KodeVoucher)); kode != "" {
		v, err := s.PromoRepo.VoucherByKode(ctx, q, kode, kunci)
		switch {
		case errors.Is(err, model.ErrNotFound):
			return pr, salah("kode_voucher", "Kode voucher "+kode+" tidak ditemukan")
		case err != nil:
			return pr, err
		case !v.Aktif || !PromoBerlaku(s.sekarang(), v.TglMulai, v.TglSelesai, v.JamMulai.String, v.JamSelesai.String, v.CabangIDs, p.CabangID):
			return pr, salah("kode_voucher", "Voucher "+kode+" tidak berlaku di cabang ini saat ini")
		case v.Kuota.Valid && int64(v.KuotaTerpakai) >= v.Kuota.Int64:
			return pr, salah("kode_voucher", "Kuota voucher "+kode+" sudah habis")
		}
		a := keAktif(v)
		in.Voucher, pr.voucher = &a, &v
	}

	// Potongan minimal belanja: pilih yang paling besar yang syaratnya terpenuhi,
	// kecuali ada voucher.
	dasar, err := Hitung(Input{Items: in.Items, PromoProduk: in.PromoProduk})
	if err != nil {
		return pr, err
	}
	totalProduk := dasar.TotalSetelahPromo
	var terbaik, berikut *model.Promo
	for i := range daftarMin {
		pm := &daftarMin[i]
		if totalProduk >= pm.MinBelanja.Int64 {
			if terbaik == nil || pm.NilaiNominal.Int64 > terbaik.NilaiNominal.Int64 {
				terbaik = pm
			}
		} else if berikut == nil || pm.MinBelanja.Int64 < berikut.MinBelanja.Int64 {
			berikut = pm
		}
	}
	switch {
	case terbaik != nil && in.Voucher != nil:
		// Tidak bisa digabung: sistem memilih potongan yang lebih besar;
		// jika sama besar, minimal belanja dipakai agar voucher pelanggan tidak terpakai sia-sia.
		potMin := min(terbaik.NilaiNominal.Int64, totalProduk)
		potVoucher := min(in.Voucher.Nominal, totalProduk)
		if potMin >= potVoucher {
			a := keAktif(*terbaik)
			in.PromoMin, in.Voucher = &a, nil
			pr.Catatan = append(pr.Catatan, "Voucher "+pr.voucher.KodeVoucher.String+" tidak dipakai: "+terbaik.Nama+
				" memberi potongan lebih besar ("+rupiah(potMin)+" ≥ "+rupiah(potVoucher)+"). Voucher tetap bisa dipakai lain kali.")
			pr.voucher = nil
		} else {
			pr.Catatan = append(pr.Catatan, "Memakai voucher karena potongannya lebih besar dari "+terbaik.Nama+
				" ("+rupiah(potVoucher)+" > "+rupiah(potMin)+").")
		}
	case terbaik != nil:
		a := keAktif(*terbaik)
		in.PromoMin = &a
	case berikut != nil && len(in.Items) > 0 && in.Voucher == nil:
		pr.Catatan = append(pr.Catatan, "Belanja "+rupiah(berikut.MinBelanja.Int64-totalProduk)+" lagi untuk "+berikut.Nama+".")
	}

	if pr.Hasil, err = Hitung(in); err != nil {
		return pr, err
	}
	if in.IsMember && p.PoinDiminta > pr.Hasil.PoinDitukar {
		pr.Catatan = append(pr.Catatan, "Tukar poin dibatasi "+itoa(pr.Hasil.MaksPoin)+" poin (maks 50% belanja dan saldo poin).")
	}
	return pr, nil
}

// Pratinjau menghitung total tanpa menyimpan (tombol "Hitung" / setiap perubahan pesanan).

func (s *TransaksiService) Pratinjau(ctx context.Context, p PermintaanCheckout) (Pratinjau, error) {
	return s.siapkan(ctx, s.DB, p, false)
}

// Checkout menyimpan transaksi dalam satu database transaction.
//
// Jika dua request Bayar berjalan bersamaan (tombol ditekan berkali-kali, atau dua kasir di cabang yang sama
// mendapat nomor transaksi yang sama), MySQL menolak salah satunya. Request itu dicoba lagi; pada percobaan
// berikutnya token yang sama sudah tersimpan sehingga transaksi yang ada dikembalikan, bukan error 500.
// buat checkout maksimal percobaan ada 3 , publik bisa dipake di handler
func (s *TransaksiService) Checkout(ctx context.Context, p PermintaanCheckout) (int64, error) {
	const maksPercobaan = 3 //dikopii ada 2 kasir misal, 2 kasih ini nginputin stok sisa 1 karen bentrok dicoba lagi maksimal 3 kali
	//misal kasir ada2 nah masing masing kasir ada 3 kali percobaan kalo 1-2 itu gagal nah coba 3 kali nya berhasil tapi cepet cepetan
	for percobaan := 1; ; percobaan++ {
		id, err := s.checkout(ctx, p)
		if err == nil || percobaan == maksPercobaan || !repository.BisaDiulang(err) {
			return id, err
		}
	}
}

//sifatnya private bisa di pake di servidce

// tugasnya ngerjain 1 kali checkout dari awal sampe simpan jadi riwayat, ini nanti fungsinya ngeksekusi yang publik
// kalo misal 2 itu nanti diekseskusi disini
func (s *TransaksiService) checkout(ctx context.Context, p PermintaanCheckout) (int64, error) { //membawa data pesanan dari kasir.mengembalikan ID transaksi
	var trxID int64
	err := repository.WithTx(ctx, s.DB, func(tx *sql.Tx) error { //Membuka database transaction
		// Tombol Bayar ditekan dua kali: kembalikan transaksi yang sudah ada.
		if p.Token != "" { //Mengecek apakah checkout sudah pernah dilakukan
			if id, ada, err := s.Repo.CariByToken(ctx, tx, p.Token); err != nil || ada {
				trxID = id
				return err
			}
		}
		pr, err := s.siapkan(ctx, tx, p, true) //Menyiapkan perhitungan transaksi
		//Mengambil harga produk dari database.
		// Memeriksa promo.
		// Memeriksa member.
		// Menghitung penukaran poin.
		// Memeriksa voucher.
		// Menghitung total pembayaran.
		if err != nil {
			return err
		} //Memastikan keranjang tidak kosong
		if len(pr.Items) == 0 {
			return salah("", "Pesanan masih kosong")
		}
		now := s.sekarang() //Membuat data transaksi
		h := pr.Hasil
		t := model.Transaksi{CabangID: p.CabangID, PenggunaID: p.PenggunaID, Waktu: now, Subtotal: h.Subtotal,
			TotalPromo: h.TotalPromo, PoinDitukar: h.PoinDitukar, PotonganPoin: h.PotonganPoin, TotalBayar: h.TotalBayar,
			PoinDiperoleh: h.PoinDiperoleh, Token: sql.NullString{String: p.Token, Valid: p.Token != ""}}
		if pr.Member != nil {
			t.MemberID = sql.NullInt64{Int64: int64(pr.Member.ID), Valid: true}
		}
		if t.NoTransaksi, err = s.Repo.NomorBerikut(ctx, tx, p.CabangID, now); err != nil {
			return err //Membuat nomor transaksi
		}
		if trxID, err = s.Repo.Tambah(ctx, tx, t); err != nil {
			return err //Menyimpan transaksi ke database
		}
		for _, it := range pr.Items {
			if err := s.Repo.TambahItem(ctx, tx, trxID, it.ProdukID, it.Nama, it.Qty, it.Harga); err != nil {
				return err //Menyimpan detail produk yang dibeli
			}
		}
		for _, r := range h.RincianPromo {
			if err := s.Repo.TambahPromo(ctx, tx, trxID, r.PromoID, r.Nilai); err != nil {
				return err //Menyimpan rincian promo
			}
		}
		if pr.voucher != nil {
			if err := s.PromoRepo.TambahPemakaian(ctx, tx, pr.voucher.ID, 1); err != nil {
				return err //Memperbarui penggunaan voucher
			}
		}
		if pr.Member == nil { // Transaksi non-member tidak memproses poin.
			return nil
		}
		mid := pr.Member.ID
		// Tukar poin: kurangi lot paling dekat kedaluwarsa dulu.
		perlu := h.PoinDitukar //Menukar poin
		for _, l := range pr.lot {
			if perlu == 0 {
				break
			}
			ambil := min(l.PoinSisa, perlu)
			status := "AKTIF"
			if l.PoinSisa == ambil {
				status = "HABIS"
			}
			if err := s.PoinRepo.UbahSisaLot(ctx, tx, l.ID, l.PoinSisa-ambil, status); err != nil {
				return err //Memperbarui sisa poin pada lot.
			}
			if err := s.PoinRepo.TambahMutasi(ctx, tx, mid, l.ID, &trxID, "TUKAR", -ambil); err != nil {
				return err //Mencatat riwayat perubahan poin dengan jenis TUKAR
			}
			perlu -= ambil
		}
		// Perolehan poin: lot baru berlaku 6 bulan.
		if h.PoinDiperoleh > 0 { //Member mendapatkan poin baru
			lotID, err := s.PoinRepo.TambahLot(ctx, tx, model.PoinLot{MemberID: mid, TransaksiID: int(trxID),
				PoinAwal: h.PoinDiperoleh, PoinSisa: h.PoinDiperoleh, TglPerolehan: now, TglKedaluwarsa: TanggalKedaluwarsa(now)})
			if err != nil {
				return err
			}
			if err := s.PoinRepo.TambahMutasi(ctx, tx, mid, int(lotID), &trxID, "PEROLEHAN", h.PoinDiperoleh); err != nil {
				return err
			}
		}
		// Tingkat dievaluasi setelah poin dihitung, jadi berlaku untuk transaksi berikutnya.
		return s.Tingkat.Evaluasi(ctx, tx, mid) //Mengevaluasi tingkat member
	})
	return trxID, err //Mengembalikan hasil checkout
}

// Struk: data lengkap untuk halaman struk.
type Struk struct {
	Transaksi model.Transaksi
	Item      []model.ItemStruk
	Promo     []model.PromoStruk
	SaldoPoin int
}

// Struk: transaksi cabang lain dijawab "tidak ditemukan" (404), bukan 403,
// supaya kasir tidak bisa menebak transaksi mana saja yang ada (materi #12).
// mengambil data untuk halaman struk
func (s *TransaksiService) Struk(ctx context.Context, u model.Pengguna, id int) (Struk, error) {
	var st Struk //Menyiapkan tempat penyimpanan data
	var err error
	if st.Transaksi, err = s.Repo.CariByID(ctx, id); err != nil { //Mengambil data transaksi
		return st, err
	}
	if !u.BolehLihat(st.Transaksi) { //Memeriksa hak akses
		return st, model.ErrNotFound
	}
	if st.Item, err = s.Repo.Item(ctx, id); err != nil {
		return st, err //Mengambil detail produk
	}
	if st.Promo, err = s.Repo.Promo(ctx, s.DB, id); err != nil {
		return st, err //Mengambil promo
	}
	if st.Transaksi.MemberID.Valid { //Mengambil saldo poin member
		m, err := s.MemberRepo.CariByID(ctx, int(st.Transaksi.MemberID.Int64))
		if err == nil {
			st.SaldoPoin = m.PoinAktif
		}
	}
	return st, nil
}

func (s *TransaksiService) Daftar(ctx context.Context, cabangID int, tgl time.Time) ([]model.Transaksi, error) {
	return s.Repo.Semua(ctx, cabangID, tgl) //mengambil riwayat transaksi
}

// Struk()	Daftar()
// Mengambil satu transaksi.	Mengambil banyak transaksi.
// Berdasarkan ID.	Berdasarkan cabang dan tanggal.
// Untuk detail struk.	Untuk riwayat transaksi.

// UntukDibatalkan mengambil transaksi sekaligus memastikan u boleh membatalkannya.
// Dipakai saat form pembatalan dibuka (GET), bukan hanya saat submit (POST).
func (s *TransaksiService) UntukDibatalkan(ctx context.Context, u model.Pengguna, id int) (model.Transaksi, error) {
	t, err := s.Repo.CariByID(ctx, id)
	if err != nil {
		return t, err
	}
	return t, cekBolehBatal(u, t, s.sekarang())
} // memeriksa transaksi sebelum form pembatalan dibuka

// cekBolehBatal: transaksi cabang lain -> 404; transaksi yang tidak boleh dibatalkan u -> 403.
// Transaksi yang sudah dibatalkan tetap boleh dibuka (panel menampilkan keterangannya).
func cekBolehBatal(u model.Pengguna, t model.Transaksi, sekarang time.Time) error {
	switch {
	case !u.BolehLihat(t):
		return model.ErrNotFound
	case t.Status == "SELESAI" && !u.BolehBatal(t, sekarang):
		return model.ErrForbidden
	}
	return nil //memeriksa aturan pembatalan
}

// Dampak: ringkasan yang ditampilkan sebelum kasir mengonfirmasi pembatalan.
type Dampak struct { //menyiapkan ringkasan akibat pembatalan
	PoinDitarik      int
	PoinDikembalikan int
	Voucher          string
}

func (s *TransaksiService) DampakBatal(ctx context.Context, id int) (Dampak, error) {
	var d Dampak                                             //menghitung dampak pembatalan transaksi.
	mutasi, err := s.PoinRepo.MutasiTransaksi(ctx, s.DB, id) //Mengambil riwayat perubahan poin
	if err != nil {
		return d, err
	}
	for _, m := range mutasi {
		if m.Jenis == "PEROLEHAN" { //Menghitung poin yang akan ditarik atau dikembalikan
			if l, err := s.PoinRepo.LotForUpdate(ctx, s.DB, m.LotID); err == nil {
				d.PoinDitarik += l.PoinSisa
			}
		} else if l, err := s.PoinRepo.LotForUpdate(ctx, s.DB, m.LotID); err == nil {
			if _, kembali := StatusLotKembali(l, s.sekarang()); kembali {
				d.PoinDikembalikan += -m.Jumlah
			}
		}
	}
	promo, err := s.Repo.Promo(ctx, s.DB, id) //Mengambil voucher
	if err != nil {
		return d, err
	}
	for _, p := range promo { //Mengambil promo yang digunakan dalam transaksi.
		if p.Jenis == JenisVoucher {
			d.Voucher = p.Nama
		}
	}
	return d, nil
} //

// StatusLotKembali: status lot setelah poin tukar dikembalikan karena pembatalan.
// Lot DITARIK (transaksi asal poinnya sudah dibatalkan) tidak menerima poin kembali,
// supaya poin dari transaksi yang batal tidak hidup lagi.
func StatusLotKembali(l model.PoinLot, sekarang time.Time) (status string, kembali bool) {
	switch { //menentukan status lot setelah poin dikembalikan
	case l.Status == "DITARIK":
		return "", false //Kalau lot sudah berstatus DITARIK, poin tidak boleh dikembalikan.
	case l.Status == "KEDALUWARSA" || !l.TglKedaluwarsa.After(sekarang):
		return "KEDALUWARSA", true //Kalau lot sudah kedaluwarsa, poin dikembalikan dengan status tetap KEDALUWARSA.
	}
	return "AKTIF", true //Kalau lot belum kedaluwarsa dan tidak ditarik, poin dikembalikan dengan status AKTIF.
}

// Batalkan: transaksi tidak dihapus, hanya berstatus DIBATALKAN.
func (s *TransaksiService) Batalkan(ctx context.Context, u model.Pengguna, id int, alasan string) error {
	alasan = strings.TrimSpace(alasan) //benar-benar membatalkan transaksi Membersihkan dan memvalidasi alasan
	if alasan == "" {
		return salah("alasan", "Alasan pembatalan wajib diisi")
	}
	if utf8.RuneCountInString(alasan) > 255 {
		return salah("alasan", "Alasan maksimal 255 karakter")
	}
	return repository.WithTx(ctx, s.DB, func(tx *sql.Tx) error { //Memulai database transaction
		t, err := s.Repo.CariForUpdate(ctx, tx, id) //Mengambil transaksi dengan penguncian
		if err != nil {
			return err
		}
		// Dicek lagi saat submit: request POST bisa dikirim tanpa membuka form (materi #12).
		if err := cekBolehBatal(u, t, s.sekarang()); err != nil { //Memeriksa hak akses lagi
			return err
		}
		if t.Status != "SELESAI" { //Memastikan transaksi belum dibatalkan
			return salah("", "Transaksi "+t.NoTransaksi+" sudah dibatalkan")
		}
		if err := s.Repo.TandaiBatal(ctx, tx, id, alasan); err != nil {
			return err //Mengubah status transaksi
		}
		trx := int64(id)
		now := s.sekarang()
		mutasi, err := s.PoinRepo.MutasiTransaksi(ctx, tx, id) //Memproses pengembalian dan penarikan poin
		if err != nil {
			return err
		}
		for _, m := range mutasi {
			l, err := s.PoinRepo.LotForUpdate(ctx, tx, m.LotID)
			if err != nil {
				return err
			}
			switch m.Jenis {
			case "PEROLEHAN": // tarik poin yang diperoleh; yang sudah terpakai tidak bisa ditarik
				if l.PoinSisa > 0 { //Jika jenisnya PEROLEHAN Artinya member sebelumnya memperoleh poin dari transaksi. Saat transaksi dibatalkan, poin yang masih tersisa ditarik.
					if err := s.PoinRepo.TambahMutasi(ctx, tx, l.MemberID, l.ID, &trx, "TARIK", -l.PoinSisa); err != nil {
						return err
					} //Kemudian sisa lot diubah menjadi nol dan statusnya DITARIK.
				}
				if err := s.PoinRepo.UbahSisaLot(ctx, tx, l.ID, 0, "DITARIK"); err != nil {
					return err
				}
			case "TUKAR": // kembalikan ke lot asal; lot yang sudah lewat masa berlaku tetap kedaluwarsa
				//Jika jenisnya TUKAR: Artinya member sebelumnya menggunakan poin untuk mendapatkan potongan pembayaran.
				//Ketika transaksi dibatalkan, poin yang digunakan akan dikembalikan ke lot asal jika masih memenuhi aturan.
				status, kembali := StatusLotKembali(l, now)
				if !kembali {
					continue
				}
				//Sistem menentukan apakah lot masih bisa menerima pengembalian.
				//Kalau bisa, sisa poin diperbarui dan mutasi KEMBALI dicatat.
				if err := s.PoinRepo.UbahSisaLot(ctx, tx, l.ID, l.PoinSisa-m.Jumlah, status); err != nil {
					return err
				}
				if err := s.PoinRepo.TambahMutasi(ctx, tx, l.MemberID, l.ID, &trx, "KEMBALI", -m.Jumlah); err != nil {
					return err
				}
			}
		}
		// kembalikan kuota voucher
		promo, err := s.Repo.Promo(ctx, tx, id) //Mengembalikan kuota voucher
		if err != nil {
			return err
		}
		for _, p := range promo { //Mengambil promo yang digunakan pada transaksi.
			if p.Jenis == JenisVoucher {
				if err := s.PromoRepo.TambahPemakaian(ctx, tx, p.PromoID, -1); err != nil {
					return err
				}
			}
		}
		// transaksi batal tidak dihitung lagi untuk tingkat member
		if t.MemberID.Valid { //
			return s.Tingkat.Evaluasi(ctx, tx, int(t.MemberID.Int64))
		}
		return nil
	})
}
