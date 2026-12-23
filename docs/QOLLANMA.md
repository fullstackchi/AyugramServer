# ayugram-server: qisqa qo'llanma

Bu dastur Telegram akkauntingizga ulanadi va o'chirilgan yoki tahrirlangan xabarlarni saqlab qoladi. Hikoyangizni (story) kimlar ko'rganini ham eslab qoladi. Kompyuteringiz o'chiq bo'lsa ham server ishlayveradi, AyuGram keyin xabarlarni undan oladi. To'liq ma'lumot: [README.md](../README.md) (inglizcha).

**Belgilar:** ✅ – soxta (sinov uchun) Telegram bilan sinalgan. ⚠️ – hali hech kim sinamagan. Linux buyruqlari yangi Debian 13 da, 1 yadro va 1 GB xotira bilan sinalgan. Haqiqiy Telegramga bu dastur bilan hali hech kim kirmagan.

**Maxsus AyuGram Desktop kerak:** sozlamalarida "Server" sahifasi bor versiya. U hali e'lon qilinmagan. Oddiy AyuGram bu server bilan ishlamaydi.

## Avval o'qing: eng muhim ogohlantirishlar

1. **Akkaunt uchun xavf bor.** Telegram norasmiy dasturlarni kuzatadi va akkauntni cheklashi yoki bloklashi mumkin. Dastur ehtiyotkor ishlaydi, lekin xavf nolga teng emas.
2. **Kirish kodini hech kimga bermang.** Uni faqat shu dasturga yozing. Telegram chatiga ham yozmang, hatto o'zingizga ham: kod darhol bekor bo'ladi.
3. **`ayusrv1://` havolasi – parol.** Kimda u bo'lsa, saqlangan xabarlaringizni o'qiy oladi.
4. **Ma'lumotlar papkasining nusxasini hech qachon ishga tushirmang.** Bitta kirish ikki joyda ishlasa, Telegram uni bekor qiladi. Papkada akkauntingizga kirish ham bor, shuning uchun uni hech kimga bermang.

## 1. Nima kerak

- Doim yoniq turadigan kompyuter yoki server, Linux yoki Windows. Quyidagi jadvalga qarang.
- Ochiq TCP port: 8443.
- "Server" sahifasi bor AyuGram Desktop.
- **API id va API hash** ⚠️: <https://my.telegram.org> saytini oching, telefon raqamingiz bilan kiring, "API development tools" ni tanlang va ilova yarating (nomi istalgancha). "App api_id" va "App api_hash" ni nusxalab oling. Hashni parol kabi saqlang.

| | Qancha kerak | Qayerdan ma'lum |
|---|---|---|
| Xotira (RAM) | 1 GB yetadi. Dokploy bilan kamida 2 GB | Dasturning o'zi 26–140 MB oladi, butun Debian u bilan birga taxminan 310 MB, Docker bilan 360 MB. 1 GB xotirali Linuxda, soxta Telegram bilan o'lchangan. 2 GB – Dokploy talabi |
| Protsessor | 1 yadro, Intel/AMD yoki 64 bitli ARM | Xabarlar orasida dastur deyarli ishlamaydi |
| Disk | Taxminan 25 GB bo'sh joy. Dokploy bilan kamida 30 GB | 20 GB – fayllar uchun odatdagi chegara. Matnlar va o'chirilgan xabarlarning fayllari yillar davomida qo'shilib boradi |
| Internet trafigi | Chatlaringizga keladigan hamma fayllar hajmicha | O'lchanmagan. Server har bir yangi faylni bir marta yuklab oladi, chunki qaysi xabar o'chirilishini oldindan bilmaydi |

Trafik cheklangan bo'lsa, `AYUGRAM_MAX_FILE` va `AYUGRAM_MAX_CHANNEL_FILE` sozlamalarini kamaytiring (README, "Settings").

## 2. Serverni ishga tushirish (bittasini tanlang)

Serverda hech narsa kompilyatsiya qilinmaydi: tayyor dasturlar `bin` papkasida turibdi. **A** va **B** uchun avval serverga SSH bilan kiring va loyihani yuklab oling:

```sh
sudo apt install git
git clone --depth 1 https://github.com/fullstackchi/AyugramServer.git
cd AyugramServer
```

**A. Linux, systemd bilan** ✅ – eng yengil yo'l, 1 GB xotirali server uchun ham mos. ARM server bo'lsa, `amd64` o'rniga `arm64` yozing (`uname -m` buyrug'i ARM'da `aarch64` deb javob beradi). ARM uchun dastur haqiqiy ARM kompyuterda hali sinalmagan ⚠️:

```sh
sudo install -m 755 bin/ayugram-server-linux-amd64 /usr/local/bin/ayugram-server
sudo useradd --system --home-dir /var/lib/ayugram-server --shell /usr/sbin/nologin ayugram
sudo install -m 644 packaging/ayugram-server.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now ayugram-server
sudo ufw allow 8443/tcp
sudo -u ayugram /usr/local/bin/ayugram-server login
```

**B. Docker** ✅ – Docker hali yo'q bo'lsa, avval `sudo apt install docker.io`:

```sh
docker build -t ayugram-server .
docker run -d --name ayugram --restart unless-stopped -p 8443:8443 -v ayugram-data:/data ayugram-server
docker exec -it ayugram ayugram-server login
```

**C. Dokploy** ⚠️ – Dokploy'ning o'zida hali sinalmagan, sozlamalari Docker Swarm bilan sinalgan. Dokploy o'zi kamida 2 GB xotira va 30 GB disk talab qiladi. Server kichikroq bo'lsa, A yoki B ni tanlang.

1. Yangi "Application" yarating. "Provider" bo'limida **Git** ni tanlang. "Repository URL": `https://github.com/fullstackchi/AyugramServer.git`, "Branch": `main`. Saqlang ("Save").
2. "Build Type": **Dockerfile**, "Docker File": `Dockerfile`. Saqlang.
3. "Advanced" bo'limida "Volume Mount" qo'shing: "Volume Name" – `ayugram-data`, "Mount Path" – `/data`. **Busiz har bir yangi deploy hamma xabarni va kirishni yo'qotadi.**
4. "Advanced" → "Ports": "Published Port" 8443, "Published Port Mode" **Host**, "Target Port" 8443, TCP. Domen qo'shmang.
5. "Replicas" 1 bo'lib qolsin. "Swarm Settings" → "Update Config" da "Order": `stop-first`. Busiz yangilash ishlamaydi.
6. "Deploy" ni bosing. Keyin serverga SSH bilan kiring. `docker ps` konteyner nomini ko'rsatadi: `docker exec -it NOMI ayugram-server login`. Dokploy ichidagi terminal bu yerda ishlamaydi.

**D. Windows kompyuter** ✅ – kompyuter o'chiq yoki uyquda bo'lsa, hech narsa saqlanmaydi. Windows uchun tayyor fayl bu yerda yo'q, uni bir marta o'zingiz yasaysiz (taxminan 6 GB xotira kerak):

1. <https://go.dev/dl/> dan Go dasturini o'rnating.
2. <https://github.com/fullstackchi/AyugramServer> sahifasida "Code" → "Download ZIP" ni bosing va arxivni oching.
3. Ochilgan papkada terminal oching va yozing: `go build -o ayugram-server.exe ./cmd/ayugram-server`
4. Keyin yozing: `.\ayugram-server.exe` va savollarga javob bering (3-bo'lim). Oynani yopmang: dastur shu oynada ishlaydi. Boshqa buyruqlar uchun ikkinchi terminal oching.
5. Ctrl+C dasturni to'xtatadi. Keyingi safar u hech narsa so'ramaydi. O'zi ishga tushishi uchun Task Scheduler kerak ⚠️, sozlash README'da.

## 3. Birinchi kirish: dastur savollari ✅

| Dastur so'raydi | Siz yozasiz |
|---|---|
| `API id:` | Faqat raqamlar |
| `API hash (it stays invisible while you type or paste):` | 32 ta belgi. Ekranda ko'rinmaydi, bu normal. O'ng tugma bilan qo'ying va Enter bosing |
| `Phone number with country code, for example +1 202 555 0100:` | Masalan, `+998 90 123 45 67` |
| `Code:` yoki `Code, or "resend" if it did not arrive:` | Kod Telegram ilovangizga yoki SMS bilan keladi. Kelmasa, ikkinchi savolda `resend` deb yozing |
| `Two-step verification password:` | Ikki bosqichli parolingiz (bo'lsa). U ham ko'rinmaydi. Savolda parol uchun eslatma (`hint`) ham bo'lishi mumkin |
| `Address of this server (press Enter for ...):` | Ijaraga olingan serverda uning ochiq IP manzili. AyuGram shu kompyuterning o'zida bo'lsa: `127.0.0.1` |

- Istalgan savolda Ctrl+C bosib to'xtash mumkin. Kirish tugamaguncha hech narsa saqlanmaydi.
- To'rt marta xato kod yoki parol yozilsa, dastur to'xtaydi. Darhol qayta urinmang, biroz kuting.
- `Connected: ...` yozuvi chiqsa, akkaunt ulandi. Telegram yangi qurilma haqida xabar berishi mumkin: bu siz. Settings → Devices ro'yxatidagi **"ayugram-server" qurilmasini o'chirmang**.

## 4. AyuGramni ulash ⚠️

1. Oxirida `ayusrv1://...` havolasi chiqadi. U **faqat bir marta** ko'rsatiladi. Sichqoncha bilan to'liq belgilang va o'ng tugma bilan nusxalang (Ctrl+C dasturni to'xtatib qo'yishi mumkin).
2. AyuGramda: Settings → "AyuGram Preferences" → "Server". Havolani "Connection link" ga qo'ying va "Connect" ni bosing.
3. "State" qatorida "Connected" chiqishi kerak. "No connection" chiqsa, server ishlayotganini va 8443 port ochiqligini tekshiring. Ko'p provayderlarning saytida ham alohida firewall bor.

## 5. Keyingi buyruqlar ✅

Windowsda oldiga `.\ayugram-server.exe`, systemd bilan `sudo -u ayugram /usr/local/bin/ayugram-server`, Dockerda `docker exec -it ayugram ayugram-server` yoziladi.

- `status` – hammasi ishlayaptimi.
- `login` – yana bir akkaunt qo'shish. API id so'ralganda Enter bosing. Yangi havola kerak emas.
- `link` – ikkinchi kompyuter uchun yangi havola. Har bir AyuGramga alohida havola kerak.
- `devices`, keyin `revoke RAQAM` – yo'qolgan qurilmaning havolasini bekor qilish.

**Yangilash.** **Avval zaxira nusxa oling** (README, "Backup"). Yangi dastur birinchi ishga tushganda ma'lumotlarni yangi ko'rinishga o'tkazadi, shundan keyin eski dastur ularni ocha olmaydi. Orqaga qaytishning yagona yo'li – shu nusxa. Keyin: Dokploy'da "Deploy" ni qayta bosing. Boshqa yo'llar README'ning "Update" bo'limida. Qayta kirish kerak emas.

**Hikoyalaringizni kimlar ko'rgani** ✅. Telegram bu ro'yxatni hikoya tugaganidan keyin 24 soatgina ko'rsatadi (Premium bo'lmasa). Server uni vaqtida o'qib, saqlab qoladi: kim, qachon va qanday reaksiya bilan. Sozlash kerak emas. Faqat o'z profilingizdagi hikoyalar hisobga olinadi. Server ro'yxatni hikoya chiqqanidan bir soat keyin, so'ng har 8 soatda va yopilishidan yarim soat oldin o'qiydi. Shuning uchun u doim yoniq tursin.

## 6. Birinchi kuni tekshiring

1. `status` da `Service: running` va `State: connected` bo'lsin ✅.
2. Do'stingiz sizga xabar yozib, uni hamma uchun o'chirsin. `Deleted and edited messages saved` soni oshishi kerak ✅. Xabar AyuGramda ham ko'rinishi kerak ⚠️.
3. `Last sign of life` yarim soatdan eski bo'lmasin.
4. Kun davomida bir necha marta `status` va logni ko'ring: Windowsda oynaning o'zi, systemd'da `journalctl -u ayugram-server`, Dockerda `docker logs ayugram`.
5. `LOGIN REQUIRED` chiqsa: xabarlar joyida, `login` ni qayta bajaring. `FROZEN` chiqsa: Telegram akkauntni muzlatgan, `status` dagi izohni o'qing.
