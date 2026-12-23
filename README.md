<p align="center">
  <img src="assets/social-preview.png" alt="thane: A terminal coding agent that answers to you. OpenAI, Anthropic, Gemini, Ollama, Claude Code" width="100%">
</p>

<p align="center">
  <b>Any model. Every action passes your permission gate.</b>
</p>

<p align="center">
  <a href="https://github.com/TeeScape/thane-agent/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/TeeScape/thane-agent?color=85CED1&label=release"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-Apache--2.0-0f1f3d"></a>
  <img alt="Go" src="https://img.shields.io/badge/Go-1.23%2B-00ADD8?logo=go&logoColor=white">
  <img alt="Dependencies" src="https://img.shields.io/badge/dependencies-0-success">
  <img alt="Platforms" src="https://img.shields.io/badge/platform-macOS%20%7C%20Linux%20%7C%20Raspberry%20Pi-lightgrey">
</p>

<p align="center">
  <a href="#ภาษาไทย">ภาษาไทย</a> · <a href="#english">English</a> · <a href="https://github.com/TeeScape/thane-agent/releases/latest">Download</a>
</p>

---

|  |  |
|---|---|
| **Bring any model** | OpenAI and compatible servers, Anthropic, Gemini, local Ollama, or your logged-in Claude Code. Switch mid-session with `/provider`. |
| **You hold the gate** | Four modes: `readonly`, `ask`, `auto-edit`, `yolo`. Secret files and dangerous commands always ask, even in `yolo`. |
| **Zero dependencies** | Go standard library only: one static binary and no third-party code to trust. |
| **Keys stay home** | Keys are redacted from every error and never follow a redirect to another host. No telemetry. |

```sh
go install github.com/TeeScape/thane-agent/cmd/thane@latest
thane doctor            # check providers and keys (never prints a key)
thane                   # start a session in the current folder
```

---

## ภาษาไทย

### thane คืออะไร

`thane` เป็น coding agent บน terminal เขียนใหม่ทั้งหมดด้วย Go
ใช้แค่ standard library ไม่มี dependency ภายนอก
เลือก model backend ได้เอง:

- **OpenAI** และ server ที่ใช้ API แบบ OpenAI ได้
- **Anthropic Claude API**
- **Google Gemini**
- **Ollama** ที่รันในเครื่อง
- **Claude Code** คือ `claude` CLI ที่ login ไว้แล้ว ใช้แค่เป็น model
  ส่วน tool และการขออนุญาตยังเป็นของ thane

model อ่าน แก้ และค้นไฟล์ในโฟลเดอร์ที่เปิด thane ได้ และรันคำสั่ง shell ได้
ทุกอย่างที่มีผลข้างเคียงต้องผ่านด่านขออนุญาตของ thane ก่อน

### ติดตั้ง

macOS, Linux และ Raspberry Pi ติดตั้งด้วยคำสั่งเดียว:

```sh
curl -fsSL https://raw.githubusercontent.com/TeeScape/thane-agent/main/scripts/install.sh | sh
```

[`install.sh`](scripts/install.sh) เลือก archive ให้ตามเครื่อง (Pi ที่ใช้ OS 32-bit ได้ armv7)
เช็กกับ `SHA256SUMS` แล้ววาง `thane` ไว้ที่ `~/.local/bin` ไม่ใช้ sudo
เปลี่ยนที่วางด้วย `BIN_DIR=...` หรือเลือกเวอร์ชันด้วย `THANE_VERSION=0.1.0`

หรือดาวน์โหลดเองจากหน้า [Releases](https://github.com/TeeScape/thane-agent/releases/latest)
เช็กกับ `SHA256SUMS` แล้วแตกไฟล์ใส่ไว้ใน `PATH`

หรือถ้ามี Go 1.23 ขึ้นไป ติดตั้งตรงจาก GitHub:

```sh
go install github.com/TeeScape/thane-agent/cmd/thane@latest
```

หรือ build จาก source:

```sh
git clone https://github.com/TeeScape/thane-agent.git && cd thane-agent
go build -o bin/thane ./cmd/thane
go test ./...        # test ทั้งหมดรันแบบ offline ไม่ต้องมี API key
```

### การใช้งาน

```sh
thane                          # เปิด REPL ในโฟลเดอร์ปัจจุบัน
thane "อธิบายโปรเจกต์นี้"           # เปิด REPL แล้วส่งข้อความแรกเลย
thane -p "รัน test แล้วสรุปผล"     # ตอบครั้งเดียวแล้วจบ คำตอบออก stdout
git diff | thane -p            # -p ไม่มี argument จะอ่าน prompt จาก stdin
thane -c                       # ทำต่อจาก session ล่าสุดของโฟลเดอร์นี้
thane -resume 20261211-0033    # ทำต่อจาก session ที่ระบุ (ใช้ prefix ของ id ได้)
thane init                     # สร้างไฟล์ config ตั้งต้น (ไม่เขียนทับไฟล์เดิม)
thane doctor                   # ตรวจ config, key และ endpoint (ไม่แสดง key)
thane version
```

flag: `-provider` `-model` `-mode` `-c` `-resume <id>` `-add-dir <dir>` (ใส่ซ้ำได้)
`-config` `-no-color` `-max-steps` `-no-session`

exit code: `0` สำเร็จ · `1` error · `3` โหมด `-p` หยุดเพราะครบ step limit ก่อนงานเสร็จ ·
`130` ถูกขัดจังหวะด้วย Ctrl-C · `128+N` ได้ signal SIGTERM, SIGHUP หรือ SIGQUIT (`Ctrl-\`)

คำสั่งใน REPL: `/help` `/provider [ชื่อ]` `/model [ชื่อ]` `/mode [mode]`
`/clear` `/compact` `/usage` `/sessions` `/resume <id>` `/tools` `/exit`

- Ctrl-C ระหว่าง agent ทำงาน: ยกเลิกเฉพาะงานนั้น
- Ctrl-D: ออกจากโปรแกรม
- ครบ step limit (`max_steps` หรือ `-max-steps`): ใน REPL จะขึ้นบรรทัดจางๆ ส่งข้อความต่อได้เลย
  ใน `-p` จะ exit `3` และแนะนำให้เพิ่ม `-max-steps` หรือรัน `thane -c -p "continue"`
- เปิด session เดียวกันจาก thane สองตัวพร้อมกัน (`-c`, `-resume`, `/resume`)
  ตัวหลังจะทำต่อใน session ใหม่ที่ copy ประวัติมาและแจ้งให้รู้ ไม่มีตัวไหนเขียนทับของอีกตัว

### Config

ไฟล์ config อยู่ที่ `$THANE_CONFIG` ถ้าไม่มีใช้ `$XDG_CONFIG_HOME/thane/config.json`
ถ้าไม่มีอีกใช้ `~/.config/thane/config.json`
ถ้าไม่มีไฟล์ thane ใช้ค่าตั้งต้นในตัว ถ้าอยากได้ไฟล์ไว้แก้ให้รัน `thane init`

```json
{
  "default_provider": "",
  "mode": "ask",
  "max_steps": 60,
  "bash_timeout_sec": 120,
  "show_thinking": false,
  "providers": {
    "anthropic":   {"type": "anthropic",  "model": "claude-opus-5-5",   "api_key_env": "ANTHROPIC_API_KEY", "context_window": 200000},
    "openai":      {"type": "openai",     "model": "",                  "api_key_env": "OPENAI_API_KEY",    "context_window": 272000},
    "gemini":      {"type": "gemini",     "model": "gemini-flash-latest", "api_key_env": "GEMINI_API_KEY",    "context_window": 1000000},
    "ollama":      {"type": "ollama",     "model": "",  "base_url": "http://127.0.0.1:11434", "context_window": 16384},
    "claude-code": {"type": "claude-cli", "model": "",                  "context_window": 200000}
  }
}
```

- entry ที่ชื่อตรงกับค่าตั้งต้นจะแทนที่ค่าตั้งต้นทั้ง entry ตั้งชื่อใหม่เพิ่มได้
  เช่น `"lmstudio": {"type": "openai", "base_url": "http://127.0.0.1:1234/v1", "model": "..."}`
- key หาตามลำดับนี้
  - `api_key_env` คือชื่อตัวแปร environment
  - `api_key_cmd` คือคำสั่งแบบ argv รันโดยไม่ผ่าน shell timeout 10 วินาที
    เช่น `["security","find-generic-password","-s","thane-openai","-w"]` สำหรับ Keychain ของ macOS
  - `api_key` คือใส่ key ในไฟล์ตรงๆ (ไม่แนะนำ thane จะเตือนถ้าไฟล์อ่านได้โดยคนอื่น)
- gemini ลอง `$GOOGLE_API_KEY` เป็นตัวสุดท้าย
- `max_tokens` และ `extra` เป็นตัวเลือกเฉพาะ adapter ดู doc ของแต่ละ package
  เช่น `reasoning_effort`, `thinking`, `think`, `claude_bin`
- ไม่ได้ระบุ `default_provider` จะเลือกตัวแรกที่ใช้ได้ตามลำดับ
  anthropic → openai → gemini → claude-code → ollama
- session และประวัติการพิมพ์เก็บที่ `$XDG_DATA_HOME/thane` หรือ `~/.local/share/thane`
- entry ของ ollama ที่ไม่ได้ตั้ง `context_window` ใช้ 16384 ทั้งตอนส่ง `num_ctx` ให้ Ollama
  และตอนคำนวณว่าเมื่อไรต้อง compact

### Provider

| ชื่อใน config | type | หมายเหตุ |
|---|---|---|
| `openai` | `openai` | Chat Completions ถ้าตั้ง `base_url` เป็น server ในเครื่อง ไม่ต้องมี key |
| `anthropic` | `anthropic` | Messages API, prompt caching, extended thinking ผ่าน `extra` |
| `gemini` | `gemini` | `streamGenerateContent` รองรับ thought signature ของ Gemini 3 |
| `ollama` | `ollama` | `/api/chat` ในเครื่อง ถ้าไม่ระบุ model จะเลือก model ในเครื่องที่รองรับ tool ก่อน model cloud ของ Ollama เป็นตัวเลือกสุดท้ายและมีแจ้งให้รู้ |
| `claude-code` | `claude-cli` | รัน `claude -p` แบบไม่มี tool ของ Claude Code ใช้ subscription ที่ login ไว้ |

ข้อควรรู้:

- Gemini ใช้ `gemini-flash-latest` เป็นค่าเริ่มต้น เพราะ key แบบ free tier
  ใช้ `gemini-pro-latest` ไม่ได้ (quota เป็น 0) ถ้ามี key แบบเสียเงิน ใช้
  `-model gemini-pro-latest` หรือแก้ `model` ใน config
- model ของ Ollama ที่เล็กมากอาจตอบช้าบน CPU และเรียก tool ผิดได้บ้าง
  thane รอได้นานเท่าที่ต้องรอจนกว่าจะกด Ctrl-C ถ้า model เขียน tool call เป็นข้อความ
  thane จะรันให้เฉพาะ call ชุดสุดท้ายที่ไม่มีข้อความตามหลัง (call ที่เป็นตัวอย่างในคำอธิบายจะไม่ถูกรัน)
- provider `claude-code` ต้อง login Claude Code ไว้ก่อน ถ้ายังไม่ login
  thane จะบอกให้รัน `claude` ใน terminal แล้วพิมพ์ `/login` (หรือ `claude auth login`)
  หรือเปลี่ยน provider ด้วย `/provider`

### Permission mode

| mode | อ่านไฟล์ | เขียน/แก้ไฟล์ | รันคำสั่ง |
|---|---|---|---|
| `readonly` | รันเลย | ปฏิเสธ | ปฏิเสธ |
| `ask` (ค่าตั้งต้น) | รันเลย | ถามก่อน | ถามก่อน |
| `auto-edit` | รันเลย | รันเลย | ถามก่อน |
| `yolo` | รันเลย | รันเลย | รันเลย |

- ตอนถาม ตอบได้ว่า `y` (ครั้งนี้), `a` (อนุญาตแบบเดียวกันตลอด session),
  `n` (ไม่อนุญาต), `v` (ดู diff และ argument ทุกตัวแบบเต็มแล้วค่อยตอบ)
  หรือพิมพ์คำแนะนำส่งกลับไปให้ model
  - คำตอบตอนขออนุญาตไม่ถูกเก็บลงประวัติการพิมพ์
  - คำสั่งที่มีช่องว่างหรือบรรทัดว่างยาวๆ จะแสดงเป็นจำนวน เช่น `⟨6000 spaces⟩`
    เพื่อไม่ให้ซ่อนส่วนที่อันตรายไว้นอกจอ
- "always" ของคำสั่ง shell ครอบคลุมเฉพาะรูปแบบที่ปลอดภัย เช่น `git log --oneline -5`
  คำสั่งที่มี option ที่รันโปรแกรมอื่นได้, `$`, glob หรือ `npm install <ชื่อ package>` จะถามใหม่
- งานที่แตะ secret หรือดูอันตราย thane จะถามทุกครั้งแม้ในโหมด `yolo` และไม่มีตัวเลือก "always"
  เช่น `.env`, `~/.ssh`, `sudo`, `rm -rf ~`, `git push --force`, การเขียนใต้ `.git/`,
  `git fetch --upload-pack=…`, `git config --global`, `export X_TOKEN=…`
- `readonly` ปฏิเสธการเขียนและการรันคำสั่งทั้งหมด
- ใน `-p` ไม่มีใครตอบคำถาม สิ่งที่ต้องขออนุญาตจะถูกปฏิเสธพร้อมบอกเหตุผล
  ถ้าต้องการให้ทำได้ให้ใช้ `-mode auto-edit` หรือ `-mode yolo`

### Security model

- **ไม่มี dependency ภายนอก** มีแค่ Go standard library `go.mod` ไม่มี `require`
- **ไม่มี telemetry** ติดต่อ network เฉพาะ endpoint ของ provider ที่เลือก
  ยกเว้น `thane doctor` ซึ่งเช็กทุก provider ที่ตั้งไว้เพราะผู้ใช้สั่งเอง
  thane ไม่ตาม HTTP redirect (3xx เป็น error) key จึงไม่ถูกส่งไป host อื่น
  และ anthropic/gemini ไม่ยอมส่ง key ผ่าน `http://` ไป host ที่ไม่ใช่เครื่องตัวเอง
- **key ไม่หลุด** ไม่ถูกพิมพ์ ไม่ถูกเขียนลง log, session หรือ error message
  (มีการ redact) ไฟล์ session และ history เป็น `0600` อยู่ในโฟลเดอร์ `0700`
- **จำกัดพื้นที่ไฟล์** file tool ใช้ได้แค่ในโฟลเดอร์ที่เปิด thane และโฟลเดอร์จาก `-add-dir`
  มีการ resolve symlink ก่อนเช็ก จึงใช้ symlink ชี้ออกนอก workspace ไม่ได้
  ต้องอ่านไฟล์ก่อนถึงจะเขียนทับได้
- **ไฟล์ที่ดูเป็น secret** search tool จะข้ามไป ถ้าอ่านตรงๆ ต้องขออนุญาตเสมอ
  เพราะเนื้อหาจะถูกส่งไปที่ provider
  - เช่น `.env*`, `.envrc`, `.netrc`, `.npmrc`, `.pgpass`, `.git-credentials`, `.git/config`,
    `id_rsa*`, `id_ed25519*`, `*.pem`, `*.key`, `*.tfvars`, `*.tfstate`, `.vault-token`,
    `credentials` (และ `.json`/`.yaml`/`.toml`), ประวัติ shell (`.bash_history`, `.zsh_history`, `fish_history`, …)
    และทุกอย่างใต้ `~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`, `~/.docker`, `~/.config/gcloud`,
    `~/.config/gh`, `~/.password-store`, `~/Library/Keychains`
  - โฟลเดอร์ config, session และประวัติการพิมพ์ของ thane เองก็นับเป็น secret
    ถ้าเปิด thane ใน `$HOME` หรือในโฟลเดอร์ที่มีโฟลเดอร์เหล่านี้อยู่ thane จะเตือน
  - เทียบชื่อแบบไม่สนตัวพิมพ์เล็กใหญ่เหมือน file system ของ macOS
    `.SSH`, `id_rſa` และ `.ßh` นับเป็นชื่อเดียวกับ `.ssh`, `id_rsa`
  - hard link ที่ชี้ไปไฟล์ secret ในโฟลเดอร์เดียวกันก็นับด้วย
- **`.gitignore`** `list_dir`, `glob`, `grep` ข้ามไฟล์ตาม `.gitignore` ที่ root
  ถ้าไฟล์ใหญ่หรือซับซ้อนเกินขีดจำกัด (เช่นเกิน 1 MiB หรือ 1000 rule) จะไม่ใช้ทั้งไฟล์
  และ output บอกไว้ ไฟล์ที่ควรถูกซ่อนจึงอาจโผล่มา แต่ไม่มีไฟล์ไหนถูกซ่อนผิด
- **คำสั่ง shell** รันใน process group ของตัวเอง ถ้าหมดเวลาหรือกด Ctrl-C จะฆ่าทั้ง group
  "always allow" ของ `go test` ไม่ครอบคลุม `go test; rm -rf ~`
- **ข้อจำกัดที่ควรรู้**
  - thane ไม่ใช่ sandbox คำสั่งที่อนุญาตแล้วทำได้ทุกอย่างที่ user ทำได้
  - คำสั่ง shell ได้ environment ของคุณไปทั้งหมด รวมถึงตัวแปรที่เก็บ API key
    การดึงค่า secret แบบเห็นชัดจะถูกถามทุกครั้ง แต่ตัวตรวจเป็นแค่ heuristic
  - provider `claude-code` ส่ง system prompt ผ่าน argv ของ `claude`
  - Claude Code เองใส่ email ของบัญชีลงใน prompt ที่ส่งให้ model ทุกครั้ง thane ปิดส่วนนี้ไม่ได้
  - ไฟล์ session เก็บทุกอย่างที่ model เห็น รวมถึงไฟล์ที่คุณอนุญาตให้อ่าน

### สถานะการทดสอบ

- `go test -race ./...` ผ่านทั้งหมด ทุก test รันแบบ offline
- ทดสอบกับของจริงบนเครื่องที่พัฒนา: Ollama ในเครื่อง (model `qwen2.5-3b-16k` ที่ thane เลือกเอง)
  ผ่าน `-p`, REPL ผ่าน pipe, การขออนุญาต `write_file` ที่มี `[v]iew`,
  exit code `3` ตอนครบ step limit, `thane -c -p "continue"` ต่อจากจุดนั้น,
  คำเตือนเมื่อ session ถูก thane ตัวอื่นถือ lock อยู่ (ทำต่อใน session ใหม่) และคำเตือนเมื่อเปิดใน `$HOME`
- Gemini (`gemini-flash-latest`): binary v0.1.1 ผ่านงานอ่านไฟล์ รัน shell และเขียนไฟล์
  ด้วย key ฟรี (บางรอบช้า) และเมื่อ quota รายวันหมด thane จะหยุดพร้อมบอกเวลาที่ลองใหม่ได้
- CI (GitHub Actions): `go test -race` บน Linux amd64, Linux arm64 และ macOS,
  build ครบทุก target และลองรัน binary linux/arm64
- **ยังไม่ได้ทดสอบกับของจริง**
  - OpenAI และ Anthropic API: เครื่องนี้ไม่มี key ทดสอบแค่กับ stream จำลอง (httptest)
  - Claude Code: `claude` บนเครื่องนี้ยังไม่ได้ login ทดสอบแค่กับ script `claude` ปลอม
  - Raspberry Pi ตัวจริง (Pi 5 ใช้ page 16K ต่างจากเครื่อง CI)

### งานอัตโนมัติแบบอ่านอย่างเดียว (`thane jobs`)

ให้ model เล็กในเครื่อง (เช่น Ollama บน Raspberry Pi) ทำงานเป็นรอบตามเวลาที่ตั้ง
แล้วเขียนผลเป็นรายงาน model **แก้ไฟล์และรันคำสั่งไม่ได้**: thane รวบรวม input เอง
แล้วถาม model ในโหมด `readonly` คุณอ่านรายงานแล้วตัดสินใจเองว่าจะทำอะไรต่อ

| kind | ใช้ทำอะไร |
|---|---|
| `summarize` | สรุป log, git log หรือโน้ต |
| `triage` | คัดกรองก่อน ถ้า model เล็กว่าควรดูต่อ (`VERDICT: ESCALATE`) หรือตอบ OK โดยไม่ให้เหตุผล จะส่งให้ `escalate_provider` เช่น Gemini ดูอีกรอบ |
| `review` | ตั้งข้อสังเกตในโค้ดทีละไฟล์ โดยไม่แก้โค้ด รอบถัดไปจะดูต่อเฉพาะไฟล์ใหม่หรือไฟล์ที่เปลี่ยน |
| `draft` | ร่างเอกสารให้คนตรวจแก้ |
| `private` | งานกับข้อมูลส่วนตัว ถ้า provider ไม่ได้อยู่ในเครื่อง (loopback หรือ `private_hosts`) จะไม่ยอมรัน และทุกข้อต้องอ้างที่มา (ดูด้านล่าง) |

```sh
thane jobs init              # สร้าง ~/.config/thane/jobs.json ตัวอย่างครบ 5 แบบ (ปิดไว้ทุกอัน)
thane jobs list
thane jobs run -dry-run      # รวบรวม input แล้วบอกว่าจะส่งอะไรให้ model กี่ครั้ง ไม่ถาม model และไม่เขียนรายงาน
thane jobs run               # รันทุก job ที่เปิดอยู่
thane jobs run review-go     # รันเฉพาะ job ที่ระบุ
```

- input มาจาก `"command"` (output ของ `sh -c` ใน `dir`) หรือ `"files"` (glob ใช้ `**` ได้)
  ข้ามโฟลเดอร์ซ่อน, `.git`, `node_modules` และ `vendor`
- input ยาวเกิน `max_input_kb` (ค่าเริ่มต้น 24) จะตัดตรงกลางออกโดยเก็บต้นกับท้ายไว้ ใน per-file mode ไฟล์ยาวจะแบ่งถามเป็นหลายส่วน
- `review` กับ `draft` ดูรอบละไม่เกิน `max_files` ไฟล์ ถ้าตั้ง `revisit_days` จะกลับมาดูไฟล์ที่ไม่ได้เปลี่ยนอีกครั้งหลังผ่านไปตามจำนวนวันนั้น
- ตรวจที่มา (`"cite"` เปิดเองสำหรับ `private` และเปิดกับ kind อื่นได้): model ต้องปิดท้ายทุกข้อด้วย `[source: ข้อความจากต้นฉบับ]`
  แล้ว thane เช็กว่าข้อความนั้นอยู่ในต้นฉบับจริงและตัวเลขในข้อนั้นอยู่ในที่มาของมัน
  ข้อที่ไม่ผ่านจะมีคำเตือนต่อท้าย และรายงานจะได้ status `check`
  ถ้า model ตอบว่าไม่มีอะไรเลยทั้งที่มี input ก็ได้ `check` เช่นกัน (ยกเว้น `review` และ `triage`)
  ท้ายรายงานจะแสดงบรรทัดที่มีตัวเลขแต่ไม่มีข้อไหนอ้างถึง ไม่เกิน 20 บรรทัด (ยกเว้น `review` และ `triage`) เผื่อ model ข้ามไป
  ส่วนนี้เป็นแค่ข้อสังเกต ไม่เปลี่ยน status และไม่เห็นบรรทัดที่ถูกข้ามซึ่งไม่มีตัวเลข
  แต่ถ้ามีหลายไฟล์ (หรือไฟล์ถูกแบ่งหลายส่วน) แล้ว model ไม่อ้างอะไรเลยจากไฟล์หรือส่วนที่มีตัวเลข รายงานได้ `check` และบอกชื่อ
- งาน `private` ยังกันเพิ่มอีกชั้น: process ที่ถามโมเดลเช็ก provider ซ้ำเอง ไม่ใช้ proxy จาก environment
  และไม่ยอมใช้ Ollama cloud model หรือโมเดลที่ไม่ได้ติดตั้งไว้ในเครื่อง
- รายงานอยู่ที่ `report_dir/YYYY-MM-DD/<name>.md` และมี `index.md` รวมของแต่ละวัน
  งาน per-file ที่รันหลายรอบในวันเดียวกันจะได้ `<name>-2.md`, `-3` ... ต่อกันไป
  โฟลเดอร์วันที่เก่ากว่า `keep_days` จะถูกลบ แต่เฉพาะโฟลเดอร์ที่ thane สร้างเองเท่านั้น
- การถามแต่ละครั้งรัน `thane -p -mode readonly -no-session` เป็น process แยก จึงไม่ปนกับ session ที่คุณใช้เอง
- ถ้ามีการรันซ้อนกัน ตัวหลังจะหยุดเพราะ report_dir ถูก lock อยู่
- แจ้งเตือน: ใส่ `"notify": {"url": "https://ntfy.sh/<topic>"}` ในไฟล์ jobs แล้วเมื่อมี job ที่ได้สถานะ
  failed / flagged / escalated / check / partial จะส่งข้อความสั้นๆ ไป 1 ข้อความต่อรอบ
  ข้อความมีแค่ชื่อ job, สถานะ และชื่อไฟล์รายงาน ไม่มีคำตอบของโมเดล ไม่มีข้อมูลนำเข้า และไม่มีข้อความ error
  - `"format": "json"` ใช้กับ webhook ของ Slack / Discord ได้
  - `"token_env": "NTFY_TOKEN"` ใช้ token จาก environment แทนการเขียนลงไฟล์
  - `"on": [...]` เลือกเองว่าสถานะไหนต้องแจ้ง และ `"always": true` ส่งทุกรอบ
  - ลองส่งด้วย `thane jobs notify-test`

ตั้งให้รันทุกคืนบน Pi (systemd user timer ตอนตี 2):

```sh
sh scripts/pi-jobs/install-timer.sh
sudo loginctl enable-linger "$USER"   # ให้ทำงานต่อแม้ไม่ได้ login อยู่ (ทำครั้งเดียว)
journalctl --user -u thane-jobs -n 50 # ดู log รอบล่าสุด
```

ข้อจำกัด: model เล็กพลาดได้บ่อย ให้ถือว่ารายงานเป็นข้อสังเกตที่ต้องตรวจเอง
ความเร็วขึ้นกับเครื่อง ฟีเจอร์นี้ใช้ได้ตั้งแต่ v0.2.0

### ทดสอบ release บนเครื่องของคุณ (เช่น Raspberry Pi)

[`scripts/pi-test.sh`](scripts/pi-test.sh) ดาวน์โหลด release เช็ก `SHA256SUMS`
รันคำสั่งพื้นฐาน แล้วให้ model ลองอ่านไฟล์ รัน shell เขียนไฟล์ และรัน `thane jobs` (v0.2.0 ขึ้นไป)
ทุกอย่างทำในโฟลเดอร์ชั่วคราวที่มี `HOME` แยก ไม่แตะ config จริงและไม่ติดตั้งอะไร

```sh
curl -fsSLO https://raw.githubusercontent.com/TeeScape/thane-agent/main/scripts/pi-test.sh
bash pi-test.sh
```

- บน Pi 5 สคริปต์ทดสอบทั้ง `linux_arm64` และ `linux_armv7` เลือกเองด้วย `TARGETS="linux_arm64"`
- เลือก release ด้วย `VERSION=0.1.0` (ค่าเริ่มต้นคือ release ล่าสุดที่สคริปต์รู้จัก)
- การทดสอบที่ใช้ model ต้องมี Ollama ที่มี model รองรับ tools (สคริปต์เลือกให้ หรือกำหนดด้วย `THANE_MODEL=`)
  หรือ `GEMINI_API_KEY` / `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` ใน environment ถ้าไม่มีจะข้ามไป
  บังคับ provider ได้ด้วย `THANE_PROVIDER=gemini`
- ข้อ shell รันด้วย `-mode yolo` ในโฟลเดอร์ชั่วคราวเท่านั้น สคริปต์ไม่พิมพ์ key ออกมา
- provider `claude-code` ทดสอบด้วยสคริปต์นี้ไม่ได้ เพราะ login อยู่ใน `HOME` จริง

---

### License

Apache License 2.0 — ดู [LICENSE](LICENSE) และ [NOTICE](NOTICE) · ชื่อ "thane"
ไม่ได้รวมอยู่ในสิทธิ์ที่ให้ตาม license

## English

### What thane is

`thane` is a terminal coding agent, written from scratch in Go with the
standard library only. You choose the model backend:

- **OpenAI**, and any server with an OpenAI-compatible API
- **Anthropic Claude API**
- **Google Gemini**
- **Ollama**, running locally
- **Claude Code**: the `claude` CLI you are already logged into, used as a
  plain model, while thane keeps its own tools and permission checks

The model can read, edit and search files in the directory where you
started thane, and it can run shell commands. Every action with side effects
goes through thane's permission gate first.

### Install

On macOS, Linux or a Raspberry Pi:

```sh
curl -fsSL https://raw.githubusercontent.com/TeeScape/thane-agent/main/scripts/install.sh | sh
```

[`install.sh`](scripts/install.sh) picks the archive for your machine (a Pi
with a 32-bit OS gets armv7), checks it against `SHA256SUMS`, and puts `thane`
in `~/.local/bin`, without sudo. Set `BIN_DIR=...` to install elsewhere, or
`THANE_VERSION=0.1.0` to pick a release.

Or download an archive yourself from
[Releases](https://github.com/TeeScape/thane-agent/releases/latest), check it
against `SHA256SUMS`, and put `thane` on your `PATH`.

Or, with Go 1.23 or newer, install straight from GitHub:

```sh
go install github.com/TeeScape/thane-agent/cmd/thane@latest
```

Or build from source:

```sh
git clone https://github.com/TeeScape/thane-agent.git && cd thane-agent
go build -o bin/thane ./cmd/thane
go test ./...        # every test runs offline; no API keys needed
```

### Usage

```sh
thane                          # interactive session in the current directory
thane "explain this project"   # interactive, with a first message
thane -p "run the tests and summarise"   # answer once; the answer goes to stdout
git diff | thane -p            # -p with no arguments reads the prompt from stdin
thane -c                       # continue the latest session of this directory
thane -resume 20261211-0033    # resume a session (a unique id prefix is enough)
thane init                     # write a default config file (never overwrites)
thane doctor                   # check config, keys and endpoints (never prints keys)
thane version
```

Flags: `-provider` `-model` `-mode` `-c` `-resume <id>` `-add-dir <dir>`
(repeatable) `-config` `-no-color` `-max-steps` `-no-session`.

Exit codes: `0` success · `1` error · `3` `-p` stopped at the step limit
before the task was done · `130` interrupted with Ctrl-C · `128+N` on
SIGTERM, SIGHUP or SIGQUIT (`Ctrl-\`).

REPL commands: `/help` `/provider [name]` `/model [name]` `/mode [mode]`
`/clear` `/compact` `/usage` `/sessions` `/resume <id>` `/tools` `/exit`.

- Ctrl-C while the agent works: cancels that request only.
- Ctrl-D: quits.
- At the step limit (`max_steps` or `-max-steps`) the REPL shows a dim note
  and you can simply send another message; `-p` exits with `3` and
  suggests raising `-max-steps` or running `thane -c -p "continue"`.
- If two thane processes open the same session (`-c`, `-resume`, `/resume`),
  the second one continues in a new session with a copy of the history and
  says so; neither overwrites the other.

### Config

The config file is `$THANE_CONFIG`. If that is not set, thane uses
`$XDG_CONFIG_HOME/thane/config.json`, and otherwise
`~/.config/thane/config.json`. Without a file thane uses its built-in defaults.
Run `thane init` to get a file to edit. The built-in defaults are the JSON
shown in the Thai section above.

- An entry with the same name as a default replaces that whole default
  entry. You can also add new names, e.g.
  `"lmstudio": {"type": "openai", "base_url": "http://127.0.0.1:1234/v1", "model": "..."}`.
- Keys are looked up in this order:
  - `api_key_env`: the name of an environment variable.
  - `api_key_cmd`: an argv array, run without a shell, with a 10 s timeout.
    For example `["security","find-generic-password","-s","thane-openai","-w"]`
    reads the macOS Keychain.
  - `api_key`: the key written in the file. This is discouraged; thane warns
    when the file is readable by others.
- Gemini also tries `$GOOGLE_API_KEY`, last.
- `max_tokens` and `extra` hold adapter-specific options; see each package's
  doc comment. Examples: `reasoning_effort`, `thinking`, `think`,
  `claude_bin`.
- Without `default_provider`, thane picks the first usable provider in this
  order: anthropic, openai, gemini, claude-code, ollama.
- Sessions and input history live in `$XDG_DATA_HOME/thane`, or
  `~/.local/share/thane`.
- An ollama entry without `context_window` uses 16384, both for the
  `num_ctx` sent to Ollama and for deciding when to compact.

### Providers

| config name | type | notes |
|---|---|---|
| `openai` | `openai` | Chat Completions; no key needed when `base_url` points at a local server |
| `anthropic` | `anthropic` | Messages API, prompt caching, extended thinking via `extra` |
| `gemini` | `gemini` | `streamGenerateContent`, Gemini 3 thought signatures |
| `ollama` | `ollama` | local `/api/chat`; with no model set, a local tools-capable model is preferred; Ollama cloud models come last and are announced |
| `claude-code` | `claude-cli` | runs `claude -p` with Claude Code's own tools switched off, on your subscription |

Things to know:

- Gemini defaults to `gemini-flash-latest`, because free-tier keys get a
  quota of 0 for `gemini-pro-latest`. With a paid key, use
  `-model gemini-pro-latest` or change `model` in the config.
- Small Ollama models can be slow on a CPU and sometimes call tools badly.
  thane waits as long as it takes (Ctrl-C cancels). When a model writes tool
  calls as text, thane runs only the last run of calls with nothing after
  it; a call shown as an example inside an explanation is not run.
- The `claude-code` provider needs Claude Code to be logged in. If it is
  not, thane tells you to run `claude` in a terminal and type `/login` (or
  run `claude auth login`), or to switch with `/provider`.

### Permission modes

| mode | read files | write/edit files | run commands |
|---|---|---|---|
| `readonly` | run | refused | refused |
| `ask` (default) | run | ask | ask |
| `auto-edit` | run | run | ask |
| `yolo` | run | run | run |

- When thane asks, you can answer:
  - `y`: allow this call.
  - `a`: allow this kind of call for the rest of the session.
  - `n`: deny it.
  - `v`: view the whole diff and every argument in full, then answer.
  - Or type instructions, which go back to the model.
- Approval answers are not saved in the input history. Long runs of blanks
  in a command are shown as a count (e.g. `⟨6000 spaces⟩`), so padding
  cannot push the dangerous part off the screen.
- "Always" for a shell command covers only safe forms, e.g.
  `git log --oneline -5`. Options that can run other programs, `$`,
  globs, or `npm install <package>` ask again.
- Calls that touch secrets or look dangerous always ask, even in `yolo`,
  and never offer "always". Examples: `.env`, `~/.ssh`, `sudo`,
  `rm -rf ~`, `git push --force`, writes under `.git/`,
  `git fetch --upload-pack=…`, `git config --global`, `export X_TOKEN=…`.
- `readonly` refuses all writes and commands.
- In `-p` mode nobody can answer, so calls that need approval are denied
  with an explanation. Use `-mode auto-edit` or `-mode yolo` to allow them.

### Security model

- **No third-party code.** thane uses only the Go standard library, and
  `go.mod` has no `require` lines.
- **No telemetry.** The only network traffic goes to the endpoint of the
  provider you selected. The exception is `thane doctor`, which you run on
  purpose and which checks every configured provider. HTTP redirects are
  never followed (a 3xx is an error), so a key is never sent to another
  host, and the anthropic and gemini adapters refuse to send a key over
  plain `http://` to anything but localhost.
- **Keys do not leak.** They are never printed, logged, saved in session
  files or included in error messages; they are redacted. Session and
  history files are `0600`, in `0700` directories.
- **File tools are confined.** They work only in the directory where thane
  started, plus any `-add-dir` directories.
  - Symlinks are resolved before the check, so a link that points outside
    the workspace is refused.
  - thane must have read a file before it may overwrite it.
- **Secret-looking files.** Search tools skip them. Reading one directly
  always asks first, because its content would be sent to the provider.
  - Examples: `.env*`, `.envrc`, `.netrc`, `.npmrc`, `.pgpass`,
    `.git-credentials`, `.git/config`, `id_rsa*`, `id_ed25519*`, `*.pem`,
    `*.key`, `*.tfvars`, `*.tfstate`, `.vault-token`, `credentials` (and
    `.json`/`.yaml`/`.toml`), shell
    histories (`.bash_history`, `.zsh_history`, `fish_history`, …), and
    everything under `~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`,
    `~/.docker`, `~/.config/gcloud`, `~/.config/gh`, `~/.password-store`
    and `~/Library/Keychains`.
  - thane's own config, session and input-history directories count too.
    thane warns when you start it in `$HOME` or in a directory that contains
    them.
  - Names are compared without case, the way the macOS file system does:
    `.SSH`, `id_rſa` and `.ßh` match `.ssh` and `id_rsa`.
  - A hard link to a secret file in the same directory counts too.
- **`.gitignore`.** `list_dir`, `glob` and `grep` skip what the root
  `.gitignore` lists. A file over the limits (e.g. over 1 MiB or 1000
  rules) is not applied at all and the output says so: ignored files may
  then show up, but nothing is hidden by mistake.
- **Shell commands.** Each runs in its own process group, and the whole
  group is killed on timeout or Ctrl-C. "Always allow `go test`" never
  covers `go test; rm -rf ~`.
- **Limits you should know:**
  - thane is not a sandbox. An approved command can do anything your user
    account can.
  - Shell commands inherit your environment, including variables that hold
    API keys. Obvious attempts to read secrets always ask, but the check is
    only a heuristic.
  - The `claude-code` provider passes its system prompt on `claude`'s
    command line.
  - Claude Code itself adds your account email to every prompt it sends to
    the model. thane cannot turn this off.
  - Session files hold everything the model saw, including files you
    allowed it to read.

### Testing status

- `go test -race ./...` passes; every test runs offline.
- Tried for real on the development machine: local Ollama (the model thane
  picked, `qwen2.5-3b-16k`) with `-p`, the REPL over a pipe, a
  `write_file` approval with `[v]iew`, exit code `3` at the step limit,
  `thane -c -p "continue"` from there, the warning when another thane process
  holds the session (it continues in a new one), and the warning when the
  workspace is `$HOME`.
- Gemini (`gemini-flash-latest`): the v0.1.1 binary passed a file read, a
  shell command and a file write on a free key (some runs were slow). Once
  the daily quota is gone, thane stops and shows when to retry.
- CI (GitHub Actions): `go test -race` on Linux amd64, Linux arm64 and macOS,
  cross-builds for every target, and a run of the linux/arm64 binary.
- **Not tested against the real services:**
  - OpenAI and Anthropic APIs: no key on this machine; tested only against
    simulated streams (httptest).
  - Claude Code: `claude` is not logged in on this machine; tested only
    with a fake `claude` script.
  - A real Raspberry Pi (the Pi 5 uses 16K pages, unlike the CI machines).

### Unattended read-only jobs (`thane jobs`)

Let a small local model (Ollama on a Raspberry Pi, say) work on a schedule and
write reports. The model **cannot change files or run commands**: thane gathers
the input itself and asks the model in `readonly` mode. You read the reports and
decide what to do.

| kind | for |
|---|---|
| `summarize` | condensing logs, git history, notes |
| `triage` | a first pass; when the small model says `VERDICT: ESCALATE`, or OK without reasons, the input goes to `escalate_provider` (e.g. Gemini) for a second look |
| `review` | noting problems in code file by file, never fixing them; later runs continue with new or changed files |
| `draft` | drafting documentation for a person to edit |
| `private` | work on private data; refuses any provider that is not on this machine (loopback or `private_hosts`), and every item must cite its source (below) |

```sh
thane jobs init              # write ~/.config/thane/jobs.json with one example per kind (all disabled)
thane jobs list
thane jobs run -dry-run      # gather input, show what would be sent; asks no model, writes no report
thane jobs run               # run every enabled job
thane jobs run review-go     # run the named jobs
```

- Input comes from `"command"` (the output of `sh -c` in `dir`) or `"files"` (globs, `**` works);
  hidden folders, `.git`, `node_modules` and `vendor` are skipped.
- Input over `max_input_kb` (default 24) loses its middle, keeping start and end; in per-file
  mode a long file is asked about in parts.
- `review` and `draft` look at up to `max_files` files a run; `revisit_days` looks again at
  unchanged files after that many days.
- Source checks (`"cite"`, on for `private`, available to any kind): the model ends each item
  with `[source: text from the material]`; thane checks that the text is in the material and
  that the item's numbers are in its source. Items that fail get a warning and the report the
  status `check`. So does a job whose model reported nothing at all although there was input
  (except `review` and `triage`). The end of the report lists the lines with numbers that no
  item cites (up to 20, same exception), in case the model skipped them. That list is a hint: it does
  not change the status, and skipped lines without a number are not in it. With several files
  (or a file asked about in parts), though, a file or part that holds numbers and has nothing
  cited from it is named and the report gets `check`.
- `private` jobs are guarded twice: the process that asks the model checks the provider
  again, uses no proxy from the environment, and refuses Ollama cloud models and models not
  installed on the server.
- Reports go to `report_dir/YYYY-MM-DD/<name>.md` with an `index.md` per day (a per-file job
  run again the same day writes `<name>-2.md`, `-3` ...). Day folders older than `keep_days`
  are removed, but only folders thane created.
- Each ask runs `thane -p -mode readonly -no-session` as its own process, so jobs never touch
  your own sessions.
- A second run while one is going stops at once (the report folder is locked).
- Notifications: with `"notify": {"url": "https://ntfy.sh/<topic>"}` in the jobs file, a run
  with a job that ended failed, flagged, escalated, check or partial sends one short message:
  job names, statuses and report names only: never the model's answers, the input or error
  text. `"format": "json"` suits Slack and Discord webhooks; `"token_env"` names an
  environment variable with a bearer token; `"on"` picks the statuses and `"always": true`
  sends after every run. Try it with `thane jobs notify-test`.

Run it every night on a Pi (systemd user timer, 02:00):

```sh
sh scripts/pi-jobs/install-timer.sh
sudo loginctl enable-linger "$USER"   # keep running while logged out (once)
journalctl --user -u thane-jobs -n 50 # the last run's log
```

Limits: small models are often wrong; treat reports as notes to check. Speed depends on
the machine. Available from v0.2.0.

### Test a release on your machine (e.g. a Raspberry Pi)

[`scripts/pi-test.sh`](scripts/pi-test.sh) downloads a release, checks it
against `SHA256SUMS`, runs the basic commands, then has a model read a file,
run a shell command, write a file and do `thane jobs` (v0.2.0 and later). Everything happens in a temporary
directory with its own `HOME`: your real config is not touched and nothing is
installed.

```sh
curl -fsSLO https://raw.githubusercontent.com/TeeScape/thane-agent/main/scripts/pi-test.sh
bash pi-test.sh
```

- On a Pi 5 it tests both `linux_arm64` and `linux_armv7`; pick with
  `TARGETS="linux_arm64"`.
- Pick a release with `VERSION=0.1.0` (the default is the latest release the
  script knows).
- The model tests need Ollama with a tool-capable model (picked for you, or set
  `THANE_MODEL=`), or `GEMINI_API_KEY` / `ANTHROPIC_API_KEY` / `OPENAI_API_KEY`
  in the environment; without one they are skipped. Force a provider with
  `THANE_PROVIDER=gemini`.
- The shell test runs with `-mode yolo`, inside the temporary directory only.
  The script never prints keys.
- The `claude-code` provider cannot be tested this way: its login lives in
  your real `HOME`.

### License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE). The license
does not grant rights to the "thane" name.
