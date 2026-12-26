using System.Diagnostics;
using System.Net.Http;
using System.Reflection;
using System.Text;
using System.Text.Json;
using System.Text.RegularExpressions;

namespace Sesame.Desktop;

/// <summary>
/// Startet `sesame.exe ui` als Kindprozess und spricht dessen JSON-API.
/// Die Oberfläche selbst ist nativ — der Webserver dient nur als Datenquelle,
/// es wird kein Browser und kein eingebettetes WebView gebraucht.
/// </summary>
public sealed class SesameHost : IDisposable
{
    private readonly HttpClient _http = new();
    private Process? _proc;
    private string _token = "";

    public bool IsRunning => _port > 0 && _proc is { HasExited: false };
    public string LastError { get; private set; } = "";

    private int _port;

    public string BasePath { get; }

    public SesameHost()
    {
        BasePath = AppContext.BaseDirectory;
    }

    /// <summary>Version des eingebetteten Kerns — muss zu core/sesame.exe passen.</summary>
    private const string CoreVersion = "0.17.24";

    /// <summary>Fassung dieser Desktop-EXE (geht an den Kern und damit an den Hub).</summary>
    public static readonly string DesktopVersion =
        Assembly.GetExecutingAssembly().GetName().Version?.ToString(3) ?? "";

    private string? _corePath;

    /// <summary>
    /// Der Kern wird aus der eigenen Assembly entpackt, damit ausgeliefert nur
    /// eine Datei wird. Der eingebettete Kern gewinnt: eine zufällige
    /// sesame.exe neben der App ist oft zu alt und stirbt an unbekannten
    /// Flags, ohne eine Meldung zu hinterlassen. Wer den Kern tauschen will,
    /// ersetzt die entpackte Datei unter %LOCALAPPDATA%\sesame\core\.
    /// </summary>
    public string SesameExe => _corePath ??= ResolveCore();

    // FESTER NAME: Windows-Firewall-Regeln hängen am Dateipfad. Ein Name pro
    // Fassung ("sesame-0.17.22.exe") bedeutet bei jedem Update einen neuen
    // Dialog "Möchten Sie ... den Zugriff gestatten?" und eine weitere Regel.
    // Deshalb liegt der Kern immer unter sesame.exe; die Fassung steht im
    // Programm, nicht im Namen.
    private const string CoreFileName = "sesame.exe";

    private string ResolveCore()
    {
        var dir = Path.Combine(
            Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData),
            "sesame", "core");
        Directory.CreateDirectory(dir);
        var target = Path.Combine(dir, CoreFileName);
        if (File.Exists(target)) return target;

        // Umzug alter Installationen: bisher lag der Kern unter seinem
        // Fassungsnamen. Die neueste vorhandene Fassung übernehmen, statt den
        // eingebetteten (womöglich älteren) Kern zu entpacken — sonst würde
        // die App einen bereits aktualisierten Kern zurücksetzen.
        try
        {
            var alt = Directory.GetFiles(dir, "sesame-[0-9]*.exe")
                .OrderByDescending(File.GetLastWriteTimeUtc)
                .FirstOrDefault();
            if (alt != null)
            {
                File.Copy(alt, target, true);
                return target;
            }
        }
        catch { /* Umzug ist eine Bequemlichkeit, kein Muss */ }

        using var res = Assembly.GetExecutingAssembly().GetManifestResourceStream("sesame-core.exe")
            ?? throw new FileNotFoundException("eingebetteter Kern fehlt (Build ohne core/sesame.exe)");
        var tmp = target + ".new.exe";
        using (var f = File.Create(tmp)) res.CopyTo(f);
        File.Move(tmp, target, true);
        return target;
    }

    public async Task<bool> StartAsync()
    {
        if (IsRunning) return true;

        string exe;
        try
        {
            exe = SesameExe;
        }
        catch (Exception ex)
        {
            LastError = "sesame-Kern konnte nicht entpackt werden: " + ex.Message;
            return false;
        }
        if (!File.Exists(exe))
        {
            LastError = $"sesame-Kern nicht gefunden ({exe})";
            return false;
        }

        _token = Guid.NewGuid().ToString("N");
        var psi = new ProcessStartInfo(exe)
        {
            // Der Kern soll wissen, wo diese EXE liegt und wie alt sie ist:
            // nur so kann der Hub den Desktop mit aktualisieren.
            Arguments = $"ui --listen 127.0.0.1:0 --open=false --quiet --token {_token}" +
                        $" --desktop \"{Environment.ProcessPath}\" --desktop-version {DesktopVersion}",
            WorkingDirectory = BasePath,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            UseShellExecute = false,
            CreateNoWindow = true,
        };

        try
        {
            _proc = Process.Start(psi);
        }
        catch (Exception ex)
        {
            LastError = "start failed: " + ex.Message;
            return false;
        }

        if (_proc is null)
        {
            LastError = "Prozess konnte nicht gestartet werden";
            return false;
        }

        // sesame meldet genau eine Zeile: die URL mit dem echten Port. Was der
        // Kern sonst schreibt (z.B. ein unbekanntes Flag), muss in den Fehler —
        // sonst steht hier nur "keine Adresse" und niemand weiß warum.
        var err = new System.Text.StringBuilder();
        _ = Task.Run(async () =>
        {
            try
            {
                while (true)
                {
                    var line = await _proc.StandardError.ReadLineAsync();
                    if (line is null) break;
                    lock (err) err.AppendLine(line);
                }
            }
            catch { }
        });
        var deadline = DateTime.UtcNow.AddSeconds(20);
        Task<string?>? pending = null;
        while (DateTime.UtcNow < deadline)
        {
            pending ??= _proc.StandardOutput.ReadLineAsync();
            var done = await Task.WhenAny(pending, Task.Delay(500));
            if (done != pending)
            {
                if (_proc.HasExited) break;
                continue;
            }
            var line = await pending;
            pending = null;
            if (line is null) break;
            var m = Regex.Match(line, @"http://127\.0\.0\.1:(\d+)");
            if (!m.Success) continue;

            _port = int.Parse(m.Groups[1].Value);
            _http.BaseAddress = new Uri($"http://127.0.0.1:{_port}/");
            _http.DefaultRequestHeaders.Remove("X-Sesame-Token");
            _http.DefaultRequestHeaders.Add("X-Sesame-Token", _token);
            LastError = "";
            return true;
        }

        string detail;
        lock (err) detail = err.ToString().Trim();
        var first = detail.Length > 0 ? detail.Split('\n')[0].Trim() : "";
        LastError = first.Length > 0
            ? "keine Adresse vom Dienst erhalten: " + first
            : _proc.HasExited
                ? $"keine Adresse vom Dienst erhalten (Kern beendet mit Code {_proc.ExitCode})"
                : "keine Adresse vom Dienst erhalten";
        return false;
    }

    private Process? _worker;
    private Process? _idle;

    public bool WorkerRunning => _worker is { HasExited: false };

    /// <summary>Der Worker-Prozess ist zu Ende — etwa nach einem Selbst-Update.</summary>
    public event Action? WorkerExited;

    /// <summary>Zeilen des Workers (Aufträge), die die Oberfläche ins Protokoll hängt.</summary>
    public event Action<string>? WorkerLine;

    /// <summary>Startet `sesame work` als Kindprozess im gewählten Arbeitsordner.</summary>
    public bool StartWorker(string arguments)
    {
        if (WorkerRunning) return true;
        var psi = new ProcessStartInfo(SesameExe)
        {
            Arguments = arguments,
            WorkingDirectory = BasePath,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            UseShellExecute = false,
            CreateNoWindow = true,
        };
        try
        {
            _worker = Process.Start(psi);
        }
        catch (Exception ex)
        {
            LastError = "Worker-Start fehlgeschlagen: " + ex.Message;
            return false;
        }
        if (_worker is null) return false;
        _worker.EnableRaisingEvents = true;
        _worker.Exited += (_, _) => WorkerExited?.Invoke();
        _worker.OutputDataReceived += (_, e) => { if (e.Data is { Length: > 0 }) WorkerLine?.Invoke(e.Data); };
        _worker.ErrorDataReceived += (_, e) => { if (e.Data is { Length: > 0 }) WorkerLine?.Invoke(e.Data); };
        _worker.BeginOutputReadLine();
        _worker.BeginErrorReadLine();
        return true;
    }

    /// <summary>
    /// Führt einen Kern-Befehl aus und liefert Ausgabe und Rückgabewert zurück.
    /// Werkzeug-Scan, Installation und Workflow-Verwaltung laufen so über denselben
    /// Kern wie alles andere — die GUI kennt keine Sonderwege.
    /// </summary>
    public async Task<(int Code, string Output)> RunCoreAsync(string[] args, Action<string>? onLine = null)
    {
        var psi = new ProcessStartInfo(SesameExe)
        {
            WorkingDirectory = BasePath,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            UseShellExecute = false,
            CreateNoWindow = true,
        };
        foreach (var a in args) psi.ArgumentList.Add(a);
        using var proc = new Process { StartInfo = psi };
        var sb = new System.Text.StringBuilder();
        void Add(string? line)
        {
            if (line is null) return;
            sb.AppendLine(line);
            onLine?.Invoke(line);
        }
        proc.OutputDataReceived += (_, e) => Add(e.Data);
        proc.ErrorDataReceived += (_, e) => Add(e.Data);
        try
        {
            proc.Start();
        }
        catch (Exception ex)
        {
            return (1, "Start fehlgeschlagen: " + ex.Message);
        }
        proc.BeginOutputReadLine();
        proc.BeginErrorReadLine();
        await proc.WaitForExitAsync();
        return (proc.ExitCode, sb.ToString());
    }

    /// <summary>
    /// Startet den Leerlauf-Wächter als eigenen Prozess. Er hat genau eine
    /// Aufgabe: beim Hub nachfragen, wann hier zuletzt gearbeitet wurde, und
    /// nach Ablauf einen Ausschalt-Auftrag einreihen. Der Worker bleibt
    /// unangetastet — ein laufender Auftrag wird nie unterbrochen.
    /// </summary>
    public bool StartIdleWatch(string arguments)
    {
        if (IdleRunning) return true;
        var psi = new ProcessStartInfo(SesameExe)
        {
            Arguments = arguments,
            WorkingDirectory = BasePath,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            UseShellExecute = false,
            CreateNoWindow = true,
        };
        try { _idle = Process.Start(psi); }
        catch (Exception ex)
        {
            LastError = "Wächter-Start fehlgeschlagen: " + ex.Message;
            return false;
        }
        if (_idle is null) return false;
        _idle.OutputDataReceived += (_, e) => { if (e.Data is { Length: > 0 }) WorkerLine?.Invoke(e.Data); };
        _idle.ErrorDataReceived += (_, e) => { if (e.Data is { Length: > 0 }) WorkerLine?.Invoke(e.Data); };
        _idle.BeginOutputReadLine();
        _idle.BeginErrorReadLine();
        return true;
    }

    public bool IdleRunning => _idle is { HasExited: false };

    public void StopIdleWatch()
    {
        if (_idle is { HasExited: false })
        {
            try { _idle.Kill(entireProcessTree: true); } catch { /* schon weg */ }
        }
        _idle = null;
    }

    public void StopWorker()
    {
        if (_worker is { HasExited: false })
        {
            try { _worker.Kill(entireProcessTree: true); } catch { /* schon weg */ }
        }
        _worker = null;
    }

    public async Task<JsonDocument?> GetAsync(string path)
    {
        try
        {
            var body = await _http.GetStringAsync(path);
            return JsonDocument.Parse(body);
        }
        catch (Exception ex)
        {
            LastError = ex.Message;
            return null;
        }
    }

    public async Task<JsonDocument?> PostAsync(string path, object? payload)
    {
        try
        {
            var content = payload is null
                ? new StringContent("{}", Encoding.UTF8, "application/json")
                : new StringContent(JsonSerializer.Serialize(payload), Encoding.UTF8, "application/json");
            var res = await _http.PostAsync(path, content);
            var text = await res.Content.ReadAsStringAsync();
            return JsonDocument.Parse(text);
        }
        catch (Exception ex)
        {
            LastError = ex.Message;
            return null;
        }
    }

    public async Task<JsonDocument?> UploadBundleAsync(string filePath)
    {
        try
        {
            using var form = new MultipartFormDataContent();
            var bytes = await File.ReadAllBytesAsync(filePath);
            var part = new ByteArrayContent(bytes);
            part.Headers.ContentType = new System.Net.Http.Headers.MediaTypeHeaderValue("application/octet-stream");
            form.Add(part, "file", Path.GetFileName(filePath));
            var res = await _http.PostAsync("/api/bundle", form);
            return JsonDocument.Parse(await res.Content.ReadAsStringAsync());
        }
        catch (Exception ex)
        {
            LastError = ex.Message;
            return null;
        }
    }

    public void Dispose()
    {
        try
        {
            if (_proc is { HasExited: false })
            {
                _proc.Kill(entireProcessTree: true);
                _proc.WaitForExit(3000);
            }
        }
        catch { /* beim Beenden ist das nicht mehr wichtig */ }

        _http.Dispose();
        _proc?.Dispose();
    }
}
