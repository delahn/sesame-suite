<#
  Hermes Studio - Server sauber neu starten.

  Wird benutzt, wenn server.py geaendert wurde und die laufende Instanz den neuen Code
  noch nicht kennt. Optional wartet das Skript vorher auf das Ende eines Auftrags, damit
  eine laufende Antwort nicht verloren geht.

  Aufruf:
    powershell -NoProfile -ExecutionPolicy Bypass -File tools\restart_server.ps1
    powershell ... -File tools\restart_server.ps1 -SessionId 20261205-151025-6b48 -MinMessages 3
    powershell ... -File tools\restart_server.ps1 -Port 8901 -WaitSeconds 30

  Log: logs\restart.log
  Hinweis: Datei ASCII-only halten - PowerShell 5.1 liest BOM-loses UTF-8 als ANSI.
#>
param(
  [string]$SessionId = "",
  [int]$MinMessages = -1,
  [int]$WaitSeconds = 600,
  [int]$Port = 8899,
  [string]$TaskName = "",
  [string]$RerunFile = ""
)

$ErrorActionPreference = "SilentlyContinue"
$root = "C:\AI\Studio"
$log = Join-Path $root "logs\restart.log"
$api = "http://127.0.0.1:$Port"

function Log([string]$m) {
  Add-Content -Path $log -Value ("{0} {1}" -f (Get-Date -Format "yyyy-MM-dd HH:mm:ss"), $m)
}

Log "--- Neustart angefordert (Port $Port, Session '$SessionId', MinMessages $MinMessages)"

if ($SessionId -ne "" -and $MinMessages -ge 0) {
  $deadline = (Get-Date).AddSeconds($WaitSeconds)
  while ((Get-Date) -lt $deadline) {
    $s = $null
    try { $s = Invoke-RestMethod -Uri "$api/api/sessions/$SessionId" -TimeoutSec 5 } catch {}
    if ($null -ne $s -and -not $s.busy -and @($s.messages).Count -gt $MinMessages) {
      $last = @($s.messages)[-1]
      if ($last.role -eq "assistant") {
        Log ("Antwort ist persistiert ({0} Nachrichten) - starte neu" -f @($s.messages).Count)
        break
      }
    }
    Start-Sleep -Seconds 3
  }
}

# keine anderen laufenden Auftraege ueberrennen
for ($i = 0; $i -lt 200; $i++) {
  $p = $null
  try { $p = Invoke-RestMethod -Uri "$api/api/progress" -TimeoutSec 5 } catch {}
  if ($null -eq $p) { break }
  $q = 0
  if ($null -ne $p.queue) { $q = @($p.queue).Count }
  if (-not $p.active -and $q -eq 0) { break }
  if ($i -eq 0) { Log ("Auftrag laeuft noch (aktiv=" + $p.active + ", Wartende=" + $q + ") - warte auf freien Rechner") }
  Start-Sleep -Seconds 3
}

# beide server.py-Prozesse (Eltern + Kind) beenden, sonst schreibt der Rest beim
# Beenden noch seine In-Memory-Datenbank ueber die Datei
$pids = Get-CimInstance Win32_Process |
  Where-Object { $_.CommandLine -like "*$root\server.py*" } |
  Select-Object -ExpandProperty ProcessId
if ($pids) {
  Log ("beende Server-PIDs: " + ($pids -join ", "))
  foreach ($procId in $pids) { taskkill /PID $procId /T /F 2>&1 | Out-Null }
  Start-Sleep -Seconds 2
} else {
  Log "kein server.py-Prozess gefunden"
}

if ($Port -eq 8899) {
  Start-Process -FilePath "wscript.exe" -ArgumentList "`"$root\start_server_hidden.vbs`""
} else {
  $env:STUDIO_PORT = "$Port"
  Start-Process -FilePath (Join-Path $root "venv\Scripts\python.exe") `
    -ArgumentList (Join-Path $root "server.py") -WorkingDirectory $root -WindowStyle Hidden
}

$ok = $false
for ($i = 0; $i -lt 60; $i++) {
  Start-Sleep -Seconds 1
  try {
    $r = Invoke-WebRequest -Uri "$api/api/progress" -TimeoutSec 3 -UseBasicParsing
    if ($r.StatusCode -eq 200) {
      Log ("Server laeuft wieder nach {0}s, /api/progress: {1}" -f ($i + 1), $r.Content)
      $ok = $true
      break
    }
  } catch {}
}
if (-not $ok) {
  Log "FEHLER: Server antwortet nach 60s nicht - versuche boot_studio.vbs"
  Start-Process -FilePath "wscript.exe" -ArgumentList "`"$root\boot_studio.vbs`""
}
if ($ok -and $RerunFile -ne "" -and (Test-Path $RerunFile)) {
  # Auftrag nach dem Neustart neu anstossen. Der Aufruf blockt nur kurz: nach dem
  # Timeout faellt die Verbindung weg, der Server rechnet im Hintergrund weiter.
  Log "starte Auftrag neu: $RerunFile"
  try {
    $body = Get-Content -Path $RerunFile -Raw -Encoding UTF8
    Invoke-WebRequest -Uri "$api/api/chat" -Method Post -ContentType "application/json; charset=utf-8" `
      -Body ([System.Text.Encoding]::UTF8.GetBytes($body)) -TimeoutSec 8 -UseBasicParsing | Out-Null
    Log "Auftrag gestartet und abgeschlossen"
  } catch {
    Log "Auftrag angestossen (Antwort laeuft im Hintergrund weiter)"
  }
}
if ($TaskName -ne "") {
  schtasks /delete /tn $TaskName /f 2>&1 | Out-Null
  Log "Aufgabe '$TaskName' entfernt"
}
Log "--- fertig"
