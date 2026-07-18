# WA Gateway Go

Gateway WhatsApp minimal untuk server kecil:

- Go single binary + UI embedded.
- PostgreSQL untuk sesi WhatsApp, metadata, dan log testing.
- Multi-session.
- Kirim pesan teks.
- Kirim gambar melalui multipart upload.
- UI untuk tambah sesi, scan QR, connect/disconnect/logout, dan testing.
- API key untuk integrasi service-to-service.
- Tanpa Docker, Redis, Node.js, atau proses frontend build.

> **Penting:** project ini memakai `whatsmeow`, yaitu implementasi tidak resmi dari protokol WhatsApp Web Multi-Device. Ini bukan WhatsApp Business Cloud API resmi. Gunakan nomor khusus operasional, hindari spam, dan pahami bahwa perubahan protokol atau kebijakan WhatsApp dapat memengaruhi service.

## Persyaratan

- Go 1.25+
- PostgreSQL 14+
- Linux/macOS untuk development; Ubuntu direkomendasikan untuk server

## Setup cepat

```bash
cp .env.example .env
# edit DATABASE_URL, API_KEY, dan ADMIN_PASSWORD

createdb wa_gateway
make tidy
make run
```

Buka `http://127.0.0.1:8080`, login menggunakan `ADMIN_USERNAME` dan `ADMIN_PASSWORD`, buat sesi, lalu scan QR.

### Contoh membuat database Ubuntu

```bash
sudo -u postgres psql <<'SQL'
CREATE USER wa_gateway WITH PASSWORD 'GANTI_PASSWORD_KUAT';
CREATE DATABASE wa_gateway OWNER wa_gateway;
SQL
```

Gunakan:

```env
DATABASE_URL=postgres://wa_gateway:GANTI_PASSWORD_KUAT@127.0.0.1:5432/wa_gateway?sslmode=disable
```

## API

Semua `/api/v1/*` menerima salah satu:

```http
X-API-Key: YOUR_API_KEY
```

atau:

```http
Authorization: Bearer YOUR_API_KEY
```

### Kirim teks

```bash
curl -X POST http://127.0.0.1:8080/api/v1/messages/text \
  -H "X-API-Key: YOUR_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "session": "sales_01",
    "to": "628123456789",
    "text": "Halo dari service lain"
  }'
```

### Kirim gambar

```bash
curl -X POST http://127.0.0.1:8080/api/v1/messages/image \
  -H "X-API-Key: YOUR_API_KEY" \
  -F "session=sales_01" \
  -F "to=628123456789" \
  -F "caption=Invoice Anda" \
  -F "image=@./invoice.png"
```

Dokumentasi endpoint lengkap tersedia di `openapi.yaml`.

## Build dan install systemd

```bash
make build
sudo bash scripts/install-ubuntu.sh
sudo nano /opt/wa-gateway/.env
sudo systemctl restart wa-gateway
sudo systemctl status wa-gateway
journalctl -u wa-gateway -f
```

Service default bind ke `127.0.0.1:8080`, sehingga tidak langsung terbuka ke internet. Gunakan contoh `deploy/nginx.conf` dan HTTPS.

## Integrasi dari service Go lain

```go
payload := strings.NewReader(`{"session":"sales_01","to":"628123456789","text":"Halo"}`)
req, _ := http.NewRequest(http.MethodPost, "https://wa.example.com/api/v1/messages/text", payload)
req.Header.Set("Content-Type", "application/json")
req.Header.Set("X-API-Key", os.Getenv("WA_GATEWAY_API_KEY"))
resp, err := http.DefaultClient.Do(req)
```

## Perilaku sesi

- **Disconnect**: memutus koneksi websocket sementara, tetapi akun tetap tertaut dan dapat di-connect lagi.
- **Logout & hapus**: logout dari WhatsApp, menghapus kredensial whatsmeow, dan menghapus sesi dari dashboard.
- Sesi yang sudah login akan dicoba connect otomatis setelah service restart.
- Sesi pending yang belum selesai scan QR perlu menekan **Buat QR** kembali setelah restart/expiry.

## Keamanan yang diterapkan

- API key dibandingkan constant-time.
- UI memakai HTTP Basic Auth.
- Service default hanya bind localhost.
- Tidak menerima URL gambar; gambar harus di-upload untuk menghindari SSRF.
- Tipe dan ukuran gambar divalidasi.
- Request body dibatasi.
- Security headers dan rate limit in-memory dasar.
- Kredensial WhatsApp disimpan di PostgreSQL oleh `whatsmeow/sqlstore`.

Tetap pasang HTTPS, firewall, backup PostgreSQL terenkripsi, dan rotasi API key secara berkala.

## Batasan versi minimal

Project sengaja hanya menangani nomor personal (`628...`), bukan group ID, incoming webhook, template, broadcast, queue, retry terdistribusi, atau scheduling. Fitur tersebut dapat ditambahkan nanti tanpa mengubah kontrak endpoint dasar.
