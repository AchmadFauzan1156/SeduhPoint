# Database SeduhPoint

Semua query database ada di satu file, [`seduhpoint.sql`](seduhpoint.sql):

- **Bagian 1**: membuat database `seduhpoint` dan 16 tabel.
- **Bagian 2**: data contoh, yaitu 3 cabang, akun admin dan kasir, 7 menu, 2 member, dan 4 promo.

Bisa dipakai di MySQL 8 atau MariaDB 10.6+.

## Membuat database

Jalankan dari folder utama `SeduhPoint`:

```bash
mysql -u root -e "DROP DATABASE IF EXISTS seduhpoint"            # opsional: mengulang dari awal
mysql -u root --default-character-set=utf8mb4 -e "source db/seduhpoint.sql"
```

Tambahkan `-p` jika user MySQL memakai password. Bisa juga lewat phpMyAdmin atau HeidiSQL: buka tab **SQL** atau
**Import**, lalu jalankan isi `seduhpoint.sql`.

> Mengimpor ulang dengan `DROP DATABASE` menghapus semua data, termasuk transaksi yang sudah dicatat. Kalau datanya
> ingin dipertahankan, pakai perintah di bagian [Memperbarui database lama](#memperbarui-database-lama).

## Daftar tabel

| Kelompok | Tabel | Isi |
|---|---|---|
| Akun | `cabang` | Cabang kedai |
| | `pengguna` | Akun admin dan kasir (password bcrypt) |
| | `sessions` | Session login, berlaku 8 jam |
| Menu | `kategori` | Kategori menu |
| | `produk` | Menu beserta harga, foto, dan deskripsi |
| Member | `member` | Data member dan tingkatnya (Silver/Gold) |
| | `member_tingkat_riwayat` | Riwayat naik/turun tingkat |
| Promo | `promo` | Promo dan voucher |
| | `promo_cabang`, `promo_produk`, `promo_kategori` | Batasan cabang, produk, dan kategori sebuah promo |
| Transaksi | `transaksi` | Kepala transaksi: total, poin, status |
| | `transaksi_item` | Menu yang dibeli di tiap transaksi |
| | `transaksi_promo` | Promo yang dipakai di tiap transaksi |
| Poin | `poin_lot` | Poin per perolehan, berlaku 6 bulan |
| | `poin_mutasi` | Riwayat perubahan poin (dapat, tukar, tarik, kembali, kedaluwarsa) |

## Aturan penyimpanan data

- **Uang** disimpan sebagai `BIGINT` rupiah tanpa desimal.
- **Data master** (cabang, produk, member, promo) memakai soft delete lewat kolom `deleted_at`.
- **Transaksi dan mutasi poin tidak pernah dihapus.** Transaksi batal hanya berstatus `DIBATALKAN`.
- **Struk adalah catatan saat transaksi terjadi.** Karena itu `transaksi_item` menyimpan salinan `nama_produk` dan
  `harga_satuan`. Mengganti nama atau harga produk tidak mengubah struk transaksi yang sudah ada.

## Memperbarui database lama

Kalau database `seduhpoint` dibuat dari versi lama dan datanya ingin dipertahankan, jalankan perintah yang belum
pernah dijalankan.

**Tabel `sessions`** (session login disimpan di database):

```sql
CREATE TABLE IF NOT EXISTS sessions (
  token       VARCHAR(64) PRIMARY KEY,
  pengguna_id INT NOT NULL,
  expires_at  DATETIME NOT NULL,
  FOREIGN KEY (pengguna_id) REFERENCES pengguna(id) ON DELETE CASCADE,
  INDEX idx_sessions_pengguna (pengguna_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
```

**Kolom `transaksi_item.nama_produk`** (nama menu di struk tidak ikut berubah saat produk diganti namanya).
Tanpa kolom ini, checkout dan halaman struk akan error `Unknown column 'nama_produk'`.

```sql
ALTER TABLE transaksi_item ADD COLUMN nama_produk VARCHAR(100) NOT NULL DEFAULT '' AFTER produk_id;
UPDATE transaksi_item i JOIN produk p ON p.id = i.produk_id SET i.nama_produk = p.nama;
```

Baris `UPDATE` mengisi nama untuk transaksi lama dengan nama produk saat ini, karena nama aslinya tidak pernah
tersimpan.

## Akun contoh

Password akun contoh tertulis di [README utama](../README.md#akun-contoh) dan [`docs/akun-uji.md`](../docs/akun-uji.md).
Ganti lewat menu **Pengguna** sebelum dipakai sungguhan.
