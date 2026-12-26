using System.Diagnostics;
using System.Reflection;
using System.Text.Json;
using Avalonia;
using Avalonia.Controls;
using Avalonia.Layout;
using Avalonia.Media;
using Avalonia.Platform.Storage;
using Avalonia.Threading;

namespace Sesame.Desktop;

public sealed class MainWindow : Window
{
    private readonly SesameHost _host = new();
    private readonly DispatcherTimer _timer = new() { Interval = TimeSpan.FromSeconds(1.5) };

    private readonly TextBlock _statusText = new() { Foreground = Brushes.White, FontSize = 13 };
    private readonly Border _statusPill = new()
    {
        CornerRadius = new CornerRadius(999),
        Padding = new Thickness(12, 5),
        VerticalAlignment = VerticalAlignment.Center,
        Background = Brush.Parse("#3a2b2b"),
    };

    private readonly TextBlock _plain = new() { TextWrapping = TextWrapping.Wrap, Foreground = Brush.Parse("#9aa4b2"), FontSize = 13 };
    private readonly TextBlock _facts = new() { FontFamily = new FontFamily("Consolas,monospace"), FontSize = 13, Foreground = Brush.Parse("#d7dce4") };
    // Lange Zeilen (JSON, Befehle) umbrechen, statt seitlich aus dem Feld zu laufen.
    private readonly TextBlock _log = new()
    {
        FontFamily = new FontFamily("Consolas,monospace"),
        FontSize = 12,
        Foreground = Brush.Parse("#aeb6c2"),
        TextWrapping = TextWrapping.Wrap,
    };
    private readonly ScrollViewer _logScroll = new() { ClipToBounds = true };

    private readonly ComboBox _files = new() { Width = 300 };
    private readonly TextBox _pass = new() { PasswordChar = '•', Width = 300, Watermark = "Passphrase" };
    private readonly CheckBox _remember = new() { Content = "Passphrase merken", IsChecked = false, Foreground = Brush.Parse("#9aa4b2") };
    private readonly TextBlock _version = new() { Foreground = Brush.Parse("#6b7482"), FontSize = 12 };
    private readonly HashSet<string> _remembered = new(StringComparer.OrdinalIgnoreCase);
    private readonly List<string> _workerLines = new();
    private string _coreVersion = "";
    // Kommt aus dem Bundle (agent.hub) — das Feld dafür ist weg, weil das
    // Bundle es vorgibt. Bleibt für das Protokoll am Hub gespeichert.
    private string _hubUrl = "";
    // Für diese Bundles hat der Mensch am Rechner der SSH-Einrichtung zugestimmt
    // — einmal gemerkt, damit der Autostart nachts nicht fragt.
    private readonly List<string> _sshOkFor = new();
    private readonly TextBox _work = new() { Width = 300, Watermark = "Arbeitsordner, z.B. C:\\Users\\<Name>\\sesame" };
    private readonly CheckBox _accept = new() { Content = "Aufträge annehmen", Foreground = Brush.Parse("#9aa4b2") };
    // Leerlauf-Abschaltung: nach so vielen Minuten ohne Auftrag einmal ausschalten.
    // Standard ist AUS — eine neue Installation soll nichts von selbst aktivieren;
    // der Nutzer entscheidet, was eingeschaltet wird.
    // Was der laufende Wächter an Einstellung bekommen hat.
    private string _idleApplied = "";
    private bool _updateReady;
    private Button? _updBtn;
    private bool _updateChecked;
    private string _wantVersion = "";
    private readonly Avalonia.Threading.DispatcherTimer _blink =
        new() { Interval = TimeSpan.FromMilliseconds(550) };
    private bool _blinkOn;
    private bool _shuttingDown;

    private readonly CheckBox _idleOn = new() { Content = "Im Leerlauf ausschalten", IsChecked = false,
        Foreground = Brush.Parse("#9aa4b2") };
    private readonly TextBox _idleMin = new() { Width = 56, Text = "60" };
    private readonly CheckBox _boot = new() { Content = "Beim Anmelden starten", Foreground = Brush.Parse("#9aa4b2") };
    private const string TaskName = "sesame-app";
    private bool _autoAccept;
    private bool _suppressUi;
    // Werkzeuge und Workflows: eigene Karte, damit der Verbindungs-Tab nicht
    // mit Installationsknöpfen zuwächst.
    private readonly ComboBox _toolPick = new() { Width = 230 };
    private readonly TextBox _toolPath = new() { Width = 360, Watermark = @"Zielordner, z. B. C:\AI\ComfyUI" };
    private readonly TextBlock _toolState = new() { Foreground = Brush.Parse("#9aa4b2"), FontSize = 12, TextWrapping = TextWrapping.Wrap };
    private readonly TextBlock _toolList = new() { FontFamily = new FontFamily("Consolas,monospace"), FontSize = 12, Foreground = Brush.Parse("#d7dce4"), TextWrapping = TextWrapping.Wrap };
    private readonly Button _install = new() { Content = "Installieren", IsEnabled = false };
    private bool _toolsBusy;

    private readonly Button _connect = new() { Content = "Verbinden" };
    private readonly Button _disconnect = new() { Content = "Trennen", IsEnabled = false };
    private readonly TextBlock _hint = new() { Foreground = Brush.Parse("#9aa4b2"), FontSize = 12 };

    private readonly (TextBlock Dot, TextBlock Label)[] _steps = new (TextBlock, TextBlock)[4];

    public MainWindow()
    {
        Title = "sesame";
        Width = 1180;
        Height = 780;
        MinWidth = 1000;
        MinHeight = 640;
        Background = Brush.Parse("#0f1115");

        Content = BuildLayout();
        LoadSettings();

        // Beim Beenden nehmen wir unsere Kindprozesse mit. Ein Wächter, der die
        // App überlebt, würde ohne Aufsicht irgendwann ausschalten.
        Closing += (_, _) =>
        {
            _shuttingDown = true;
            _host.StopIdleWatch();
            _host.StopWorker();
        };

        // Endet der Worker von selbst (Selbst-Update), starten wir ihn neu —
        // sonst stünde die App auf "nimmt keine Aufträge", obwohl einer läuft.
        _host.WorkerExited += () => Avalonia.Threading.Dispatcher.UIThread.Post(async () =>
        {
            if (_shuttingDown || _accept.IsChecked != true) return;
            await Task.Delay(2000);
            if (_accept.IsChecked == true && !_host.WorkerRunning)
            {
                AddWorkerLine("Worker war beendet (Selbst-Update) — starte neu");
                await ToggleWorkerAsync();
            }
        });
        _suppressUi = true;
        _boot.IsChecked = TaskExists();
        _suppressUi = false;
        _host.WorkerLine += line => Dispatcher.UIThread.Post(() => AddWorkerLine(line));
        EndOtherInstances();
        Opened += async (_, _) => await BootAsync();
        Closed += (_, _) => { _timer.Stop(); _host.StopWorker(); _host.Dispose(); };
    }

    // Zwei Instanzen derselben Datei streiten um Port und Token — die neue
    // kommt dann nicht durch. Beim Start gewinnt die jüngste: alles andere,
    // was dieselbe EXE ist, wird beendet.
    private static void EndOtherInstances()
    {
        var self = System.Environment.ProcessPath;
        if (string.IsNullOrEmpty(self)) return;
        var me = System.Environment.ProcessId;
        var name = System.IO.Path.GetFileNameWithoutExtension(self);
        foreach (var p in System.Diagnostics.Process.GetProcessesByName(name))
        {
            try
            {
                if (p.Id == me) continue;
                if (!string.Equals(p.MainModule?.FileName, self, StringComparison.OrdinalIgnoreCase)) continue;
                p.Kill(entireProcessTree: true);
            }
            catch { /* schon weg oder kein Zugriff */ }
        }
    }

    private Control BuildLayout()
    {
        var root = new Grid
        {
            Margin = new Thickness(18),
            RowDefinitions = new RowDefinitions("Auto,Auto,Auto,*"),
        };

        // --- Kopfzeile
        var header = new DockPanel { LastChildFill = false };
        var headerLeft = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 14 };
        headerLeft.Children.Add(new TextBlock { Text = "sesame", FontSize = 22, FontWeight = FontWeight.SemiBold, Foreground = Brushes.White, VerticalAlignment = VerticalAlignment.Center });
        _statusPill.Child = _statusText;
        headerLeft.Children.Add(_statusPill);
        headerLeft.Children.Add(new TextBlock { Text = "WireGuard-Tunnel für diesen Rechner", Foreground = Brush.Parse("#6b7482"), FontSize = 12, VerticalAlignment = VerticalAlignment.Center });
        // Version rechts: Programm und darunter der Kern, sobald der Dienst antwortet.
        _version.VerticalAlignment = VerticalAlignment.Center;
        _version.HorizontalAlignment = HorizontalAlignment.Right;
        var versionBox = new StackPanel { HorizontalAlignment = HorizontalAlignment.Right, VerticalAlignment = VerticalAlignment.Center };
        var verText = new TextBlock
        {
            Text = $"GUI v{AppVersion()}", Foreground = Brush.Parse("#6b7482"), FontSize = 12,
            VerticalAlignment = VerticalAlignment.Center,
        };
        // Der Knopf steht immer da: er startet den Update-Weg auch dann, wenn
        // gerade nichts anliegt (der Kern sagt dann "bereits aktuell").
        _updBtn = new Button
        {
            Content = "Nach Updates suchen", FontSize = 11, Padding = new Thickness(8, 2, 8, 2),
            VerticalAlignment = VerticalAlignment.Center,
        };
        _updBtn.Click += async (_, _) => await UpdateSelfAsync();
        _blink.Tick += (_, _) =>
        {
            if (!_updateReady)
            {
                _blink.Stop();
                ApplyButtonIdle();
                return;
            }
            _blinkOn = !_blinkOn;
            ApplyButtonAlert();
        };
        // Knopf LINKS neben den beiden Zeilen und so hoch wie beide zusammen:
        // Raster mit zwei Zeilen, der Knopf ueberspannt sie beide.
        _updBtn.Content = "Update";
        _updBtn.HorizontalAlignment = HorizontalAlignment.Left;
        _updBtn.VerticalAlignment = VerticalAlignment.Stretch;
        _updBtn.Padding = new Thickness(14, 4, 14, 4);
        _updBtn.Margin = new Thickness(0, 0, 4, 0);
        Grid.SetRowSpan(_updBtn, 2);
        Grid.SetColumn(_updBtn, 0);

        var vGrid = new Grid
        {
            ColumnDefinitions = new ColumnDefinitions("Auto,Auto"),
            RowDefinitions = new RowDefinitions("Auto,Auto"),
            HorizontalAlignment = HorizontalAlignment.Right,
            VerticalAlignment = VerticalAlignment.Center,
        };
        vGrid.Children.Add(_updBtn);
        verText.Margin = new Thickness(10, 0, 0, 0);
        Grid.SetColumn(verText, 1);
        vGrid.Children.Add(verText);
        _version.Text = "sesame …";
        _version.HorizontalAlignment = HorizontalAlignment.Left;
        _version.Margin = new Thickness(10, 0, 0, 0);
        Grid.SetColumn(_version, 1);
        Grid.SetRow(_version, 1);
        vGrid.Children.Add(_version);
        versionBox.Children.Add(vGrid);
        DockPanel.SetDock(versionBox, Dock.Right);
        header.Children.Add(versionBox);
        header.Children.Add(headerLeft);
        Grid.SetRow(header, 0);
        root.Children.Add(header);

        // --- Schritte
        var stepsCard = Card(new TextBlock { Text = "SO GEHT'S", Foreground = Brush.Parse("#8b93a5"), FontSize = 11, LetterSpacing = 1 });
        var stepsGrid = new Grid { ColumnDefinitions = new ColumnDefinitions("*,*,*,*"), Margin = new Thickness(0, 10, 0, 0) };
        string[] titles = { "1. Bundle wählen", "2. Passphrase", "3. Verbinden", "4. Läuft" };
        string[] subs = { "Die .sesame aus dem Chat auf dem NAS.", "Dieselbe wie beim Ausstatten.", "Ein Klick, der Tunnel steht in Sekunden.", "Fenster darf zu, Tunnel bleibt." };
        for (int i = 0; i < 4; i++)
        {
            var dot = new TextBlock { Text = "●", FontSize = 11, Foreground = Brush.Parse("#3b414d"), VerticalAlignment = VerticalAlignment.Top, Margin = new Thickness(0, 2, 6, 0) };
            var label = new TextBlock { Text = titles[i], FontWeight = FontWeight.SemiBold, Foreground = Brush.Parse("#8b93a5"), FontSize = 13 };
            var sub = new TextBlock { Text = subs[i], Foreground = Brush.Parse("#6b7482"), FontSize = 12, TextWrapping = TextWrapping.Wrap };
            var box = new StackPanel { Spacing = 2 };
            var head = new StackPanel { Orientation = Orientation.Horizontal };
            head.Children.Add(dot);
            head.Children.Add(label);
            box.Children.Add(head);
            box.Children.Add(new TextBlock { Text = subs[i], Foreground = Brush.Parse("#6b7482"), FontSize = 12, TextWrapping = TextWrapping.Wrap, Margin = new Thickness(17, 0, 12, 0) });
            _steps[i] = (dot, label);
            Grid.SetColumn(box, i);
            stepsGrid.Children.Add(box);
        }
        ((StackPanel)stepsCard.Child!).Children.Add(stepsGrid);
        ((StackPanel)stepsCard.Child!).Children.Add(_plain);
        Grid.SetRow(stepsCard, 1);
        root.Children.Add(stepsCard);

        // --- Verbindung
        var factsCard = Card(new TextBlock { Text = "VERBINDUNG", Foreground = Brush.Parse("#8b93a5"), FontSize = 11, LetterSpacing = 1 });
        ((StackPanel)factsCard.Child!).Children.Add(_facts);
        Grid.SetRow(factsCard, 2);
        root.Children.Add(factsCard);

        // --- Steuerung
        var controlCard = Card(new TextBlock { Text = "BUNDLE", Foreground = Brush.Parse("#8b93a5"), FontSize = 11, LetterSpacing = 1 });
        var control = (StackPanel)controlCard.Child!;

        var row1 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 10, 0, 0) };
        var pick = new Button { Content = "Bundle wählen…" };
        pick.Click += async (_, _) => await PickBundleAsync();
        row1.Children.Add(_files);
        row1.Children.Add(pick);
        control.Children.Add(row1);

        var row2 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 10, 0, 0) };
        row2.Children.Add(_pass);
        row2.Children.Add(_remember);
        control.Children.Add(row2);

        // Knöpfe in einer eigenen Zeile: nebeneinander mit Passphrase und Haken
        // passen sie in der schmaleren Spalte nicht mehr.
        var row2b = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 10, 0, 0) };
        _connect.Click += async (_, _) => await ConnectAsync();
        _disconnect.Click += async (_, _) => await DisconnectAsync();
        row2b.Children.Add(_connect);
        row2b.Children.Add(_disconnect);
        control.Children.Add(row2b);

        // Arbeitsordner: hier laufen Aufträge, hier landen Dateien aus dem Tauschordner.
        var row5 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 10, 0, 0) };
        row5.Children.Add(new TextBlock { Text = "Arbeitsordner:", Foreground = Brush.Parse("#8b93a5"), FontSize = 12, VerticalAlignment = VerticalAlignment.Center, Width = 118 });
        row5.Children.Add(_work);
        var pickWork = new Button { Content = "Ordner…" };
        pickWork.Click += async (_, _) => await PickWorkDirAsync();
        row5.Children.Add(pickWork);
        control.Children.Add(row5);

        var row6 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 10, 0, 0) };
        _accept.IsChecked = false;
        _accept.IsEnabled = false;
        _accept.IsCheckedChanged += async (_, _) => await ToggleWorkerAsync();
        row6.Children.Add(_accept);
        row6.Children.Add(new TextBlock
        {
            Text = "Jeder Auftrag bekommt im Arbeitsordner einen eigenen Unterordner (auftrag-…). "
                    + "Dateien im Tauschordner des Hubs werden nach 14 Tagen gelöscht.",
            Foreground = Brush.Parse("#6b7482"), FontSize = 12, VerticalAlignment = VerticalAlignment.Center,
            TextWrapping = TextWrapping.Wrap, MaxWidth = 360,
        });
        control.Children.Add(row6);

        // Leerlauf: die Uhr läuft ab dem letzten Auftrag; abgelaufen wird genau
        // einmal ausgeschaltet. 0 = nie.
        var rowIdle = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 8, Margin = new Thickness(0, 8, 0, 0) };
        rowIdle.Children.Add(_idleOn);
        rowIdle.Children.Add(new TextBlock
        {
            Text = "nach", Foreground = Brush.Parse("#8b93a5"), FontSize = 12,
            VerticalAlignment = VerticalAlignment.Center,
        });
        rowIdle.Children.Add(_idleMin);
        rowIdle.Children.Add(new TextBlock
        {
            Text = "Minuten ohne Auftrag — dann genau einmal. Eine Minute Gnadenfrist, abbrechbar mit shutdown /a.",
            Foreground = Brush.Parse("#6b7482"), FontSize = 12, VerticalAlignment = VerticalAlignment.Center,
            TextWrapping = TextWrapping.Wrap, MaxWidth = 330,
        });
        control.Children.Add(rowIdle);

        // Schalter und Zeit wirken sofort: läuft der Worker, wird er mit den
        // neuen Werten neu gestartet.
        _idleOn.IsCheckedChanged += async (_, _) =>
        {
            _idleMin.IsEnabled = _idleOn.IsChecked == true;
            SaveSettings();
            await RestartWorkerAsync();
        };
        _idleMin.LostFocus += async (_, _) => await RestartWorkerAsync();
        _idleMin.IsEnabled = _idleOn.IsChecked == true;

        // Autostart über die Aufgabenplanung: dieselbe Aufgabe, die auch von
        // Hand angelegt wird, damit es nur einen Ort gibt, an dem sie steht.
        var row7 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 8, 0, 0) };
        row7.Children.Add(_boot);
        row7.Children.Add(new TextBlock
        {
            Text = "legt die Aufgabe \u201E" + TaskName + "\u201C an (Anmeldung, höchste Rechte)",
            Foreground = Brush.Parse("#6b7482"), FontSize = 12, VerticalAlignment = VerticalAlignment.Center,
            TextWrapping = TextWrapping.Wrap, MaxWidth = 360,
        });
        _boot.IsCheckedChanged += async (_, _) => await ToggleAutostartAsync();
        control.Children.Add(row7);

        control.Children.Add(new TextBlock { Text = _hint.Text, Foreground = Brush.Parse("#6b7482"), FontSize = 12, Margin = new Thickness(0, 8, 0, 0), TextWrapping = TextWrapping.Wrap });
        _hint.Text = "Der Knopf startet den Tunnel. Beenden mit \u201ETrennen\u201C.";

        // --- Protokoll: eigene Spalte rechts neben den Einstellungen. In einer
        // eigenen Spalte hat es eine feste Breite, und lange Zeilen brechen um,
        // statt seitlich aus dem Fenster zu laufen.
        var logCard = Card(new TextBlock { Text = "PROTOKOLL", Foreground = Brush.Parse("#8b93a5"), FontSize = 11, LetterSpacing = 1 });
        _logScroll.Content = _log;
        _logScroll.Margin = new Thickness(0, 10, 0, 0);
        _logScroll.HorizontalScrollBarVisibility = Avalonia.Controls.Primitives.ScrollBarVisibility.Disabled;
        _logScroll.VerticalScrollBarVisibility = Avalonia.Controls.Primitives.ScrollBarVisibility.Auto;
        _logScroll.ClipToBounds = true;
        // Die Breite wird gesetzt, sobald das Feld sie kennt — ein TextBlock in
        // einem ScrollViewer bekommt sonst unendlich viel Platz und bricht nie.
        _logScroll.SizeChanged += (_, e) => _log.Width = Math.Max(120, e.NewSize.Width - 24);
        ((StackPanel)logCard.Child!).Children.Add(_logScroll);

        // Zwei Reiter: Verbindung bleibt uebersichtlich, Werkzeuge und Workflows
        // liegen daneben statt darunter.
        var tabs = new TabControl { Background = Brushes.Transparent };
        tabs.Items.Add(new TabItem { Header = "Verbindung", Content = controlCard, Foreground = Brush.Parse("#d7dce4") });
        // Der Werkzeug-Reiter ist höher als das Fenster: außen scrollen, nicht innen —
        // ein ScrollViewer in der Karte schneidet sonst die erste Zeile ab.
        var toolsScroll = new ScrollViewer
        {
            Content = BuildToolsCard(),
            VerticalScrollBarVisibility = Avalonia.Controls.Primitives.ScrollBarVisibility.Auto,
            HorizontalScrollBarVisibility = Avalonia.Controls.Primitives.ScrollBarVisibility.Disabled,
            Padding = new Thickness(0, 0, 8, 0),
        };
        tabs.Items.Add(new TabItem { Header = "Werkzeuge", Content = toolsScroll, Foreground = Brush.Parse("#d7dce4") });

        var columns = new Grid { ColumnDefinitions = new ColumnDefinitions("3*,2*") };
        controlCard.Margin = new Thickness(0, 0, 7, 0);
        logCard.Margin = new Thickness(7, 0, 0, 0);
        Grid.SetColumn(tabs, 0);
        Grid.SetColumn(logCard, 1);
        columns.Children.Add(tabs);
        columns.Children.Add(logCard);
        Grid.SetRow(columns, 3);
        root.Children.Add(columns);

        return root;
    }

    private static Border Card(TextBlock title)
    {
        var panel = new StackPanel { Spacing = 0 };
        panel.Children.Add(title);
        return new Border
        {
            Background = Brush.Parse("#171a21"),
            BorderBrush = Brush.Parse("#262b36"),
            BorderThickness = new Thickness(1),
            CornerRadius = new CornerRadius(14),
            Padding = new Thickness(18),
            Child = panel,
            ClipToBounds = true,
        };
    }

    private async Task BootAsync()
    {
        SetStatus(false, "startet …");
        _plain.Text = "Dienst wird gestartet …";

        if (!await _host.StartAsync())
        {
            SetStatus(false, "Dienst nicht erreichbar");
            _plain.Text = _host.LastError;
            _hint.Text = _host.LastError + " — Details siehe Protokoll rechts.";
            return;
        }

        _timer.Tick += async (_, _) => await RefreshAsync();
        _timer.Start();
        await RefreshAsync();

        // Beim Start gleich verbinden, wenn die Passphrase gemerkt ist — sonst
        // müsste man nach jeder Anmeldung klicken, obwohl alles vorbereitet ist.
        if (_host.IsRunning && _connect.IsEnabled)
        {
            var file = SelectedFile();
            if (!string.IsNullOrEmpty(file) && _remembered.Contains(file))
            {
                _hint.Text = "Verbinde automatisch …";
                await ConnectAsync(interactive: false);
            }
        }
    }

    private async Task RefreshAsync()
    {
        var doc = await _host.GetAsync("api/state");
        if (doc is null)
        {
            SetStatus(false, "keine Antwort");
            return;
        }

        using (doc)
        {
            var root = doc.RootElement;

            // Versionen: GUI aus der Assembly, Kern aus der Antwort des Dienstes.
            if (root.TryGetProperty("version", out var verEl) && verEl.ValueKind == JsonValueKind.String)
            {
                var v = verEl.GetString() ?? "";
                if (v != _coreVersion)
                {
                    _coreVersion = v;
                    _version.Text = string.IsNullOrEmpty(v) ? "sesame …" : $"sesame {v}";
                }
                if (!_updateChecked && _hubUrl.Length > 0)
                {
                    _updateChecked = true;
                    await CheckForUpdateAsync();
                }
            }

            _remembered.Clear();
            if (root.TryGetProperty("remembered", out var remEl) && remEl.ValueKind == JsonValueKind.Array)
            {
                foreach (var item in remEl.EnumerateArray())
                {
                    var name = item.GetString();
                    if (!string.IsNullOrEmpty(name)) _remembered.Add(name);
                }
            }

            var sel = SelectedFile();
            _pass.Watermark = !string.IsNullOrEmpty(sel) && _remembered.Contains(sel)
                ? "Passphrase gemerkt — leer lassen"
                : "Passphrase";

            // Heartbeat-Zustand: ohne diese Zeile bleibt unklar, ob der Hub
            // überhaupt angefunkt wird.
            string hb = "—";
            if (root.TryGetProperty("heartbeat", out var hbEl) && hbEl.ValueKind == JsonValueKind.Object)
            {
                var hbUrl = hbEl.TryGetProperty("url", out var hbU) ? hbU.GetString() ?? "" : "";
                var hbOk = hbEl.TryGetProperty("ok", out var hbO) && hbO.ValueKind == JsonValueKind.True;
                var hbLast = hbEl.TryGetProperty("last", out var hbL) ? hbL.GetString() ?? "" : "";
                var hbErr = hbEl.TryGetProperty("last_error", out var hbE) ? hbE.GetString() ?? "" : "";
                hb = string.IsNullOrEmpty(hbUrl) ? "kein Hub gesetzt"
                    : hbOk ? $"{hbUrl} · ok {hbLast}"
                    : $"{hbUrl} · Fehler: {(string.IsNullOrEmpty(hbErr) ? "noch keine Antwort" : hbErr)}";
            }

            var st = root.TryGetProperty("status", out var s) ? s : default;
            bool ok = st.ValueKind == JsonValueKind.Object && st.TryGetProperty("ok", out var okEl) && okEl.GetBoolean();

            SetStatus(ok, ok ? "verbunden" : "nicht verbunden");

            string Get(string name) =>
                st.ValueKind == JsonValueKind.Object && st.TryGetProperty(name, out var v) && v.ValueKind == JsonValueKind.String
                    ? v.GetString() ?? "" : "";

            var addrs = st.ValueKind == JsonValueKind.Object && st.TryGetProperty("addresses", out var a) && a.ValueKind == JsonValueKind.Array
                ? string.Join(", ", a.EnumerateArray().Select(x => x.GetString()))
                : "";

            _facts.Text =
                $"Schnittstelle : {Fallback(Get("interface"))}\n" +
                $"Adresse       : {Fallback(addrs)}\n" +
                $"Peers         : {(st.ValueKind == JsonValueKind.Object && st.TryGetProperty("peers", out var p) ? p.GetInt32() : 0)}\n" +
                $"Seit          : {Fallback(Get("since"))}\n" +
                $"SSH           : {Fallback(Get("ssh"))}\n" +
                $"Heartbeat     : {hb}\n" +
                $"Letzter Fehler: {Fallback(Get("error"))}";

            if (ok)
            {
                var ssh = Get("ssh").ToLowerInvariant();
                _plain.Text = $"Verbindung steht · Adresse {addrs} · seit {Get("since")}." +
                              (ssh.Contains("disabled") ? " SSH ist in dieser Konfiguration abgeschaltet." : "");
                _plain.Foreground = Brush.Parse("#5cd39b");
            }
            else if (!string.IsNullOrEmpty(Get("error")))
            {
                _plain.Text = "Nicht verbunden: " + Get("error");
                _plain.Foreground = Brush.Parse("#f87171");
            }
            else
            {
                _plain.Text = "Nicht verbunden. Bundle wählen, Passphrase eingeben, Verbinden.";
                _plain.Foreground = Brush.Parse("#9aa4b2");
            }

            _connect.IsEnabled = !ok;
            _disconnect.IsEnabled = ok;
            _accept.IsEnabled = ok;
            // Wer den Worker dauerhaft will, soll ihn nach dem Start nicht
            // erneut anklicken müssen.
            if (ok && _autoAccept && _accept.IsChecked != true)
            {
                _accept.IsChecked = true;
            }
            SetSteps(ok ? 4 : (!string.IsNullOrEmpty(SelectedFile()) ? (_pass.Text?.Length > 0 ? 3 : 2) : 1));

            if (root.TryGetProperty("log", out var logEl) && logEl.ValueKind == JsonValueKind.Array)
            {
                var lines = logEl.EnumerateArray().Select(x => x.GetString()).ToArray();
                // Kern-Protokoll und Worker-Zeilen teilen sich die Anzeige.
                _log.Text = string.Join("\n", lines.Concat(_workerLines));
                _logScroll.ScrollToEnd();
            }
        }

        await RefreshFilesAsync();
    }

    private static string Fallback(string v) => string.IsNullOrWhiteSpace(v) ? "—" : v;

    /// <summary>
    /// Kleine Einstellungsdatei neben der Passphrase-Ablage: der Hub muss nur
    /// einmal eingetragen werden. Sie enthält kein Geheimnis.
    /// </summary>
    private static string SettingsPath() => Path.Combine(
        Environment.GetFolderPath(Environment.SpecialFolder.ApplicationData), "sesame", "desktop.json");

    private void LoadSettings()
    {
        try
        {
            var path = SettingsPath();
            if (!File.Exists(path)) return;
            using var doc = JsonDocument.Parse(File.ReadAllText(path));
            if (doc.RootElement.TryGetProperty("hub", out var hub) && hub.ValueKind == JsonValueKind.String)
                _hubUrl = (hub.GetString() ?? "").TrimEnd('/');
            if (doc.RootElement.TryGetProperty("sshOk", out var okEl) && okEl.ValueKind == JsonValueKind.Array)
            {
                _sshOkFor.Clear();
                _sshOkFor.AddRange(okEl.EnumerateArray().Select(x => x.GetString() ?? "").Where(x => x.Length > 0));
            }
            if (doc.RootElement.TryGetProperty("work", out var work) && work.ValueKind == JsonValueKind.String)
                _work.Text = work.GetString() ?? "";
            if (doc.RootElement.TryGetProperty("accept", out var acceptEl) && acceptEl.ValueKind is JsonValueKind.True or JsonValueKind.False)
                _autoAccept = acceptEl.GetBoolean();
            if (doc.RootElement.TryGetProperty("idleShutdown", out var idleEl) && idleEl.ValueKind == JsonValueKind.Number)
                _idleMin.Text = idleEl.GetInt32().ToString();
            if (doc.RootElement.TryGetProperty("idleOn", out var idleOnEl) && idleOnEl.ValueKind is JsonValueKind.True or JsonValueKind.False)
                _idleOn.IsChecked = idleOnEl.GetBoolean();
        }
        catch
        {
            // kaputte Einstellungen dürfen den Start nicht verhindern
        }
    }

    private void SaveSettings()
    {
        try
        {
            var path = SettingsPath();
            Directory.CreateDirectory(Path.GetDirectoryName(path)!);
            var json = JsonSerializer.Serialize(new
            {
                hub = _hubUrl,
                sshOk = _sshOkFor,
                work = (_work.Text ?? "").Trim(),
                accept = _autoAccept,
                idleShutdown = int.TryParse((_idleMin.Text ?? "").Trim(), out var im) ? im : 0,
                idleOn = _idleOn.IsChecked == true,
            });
            File.WriteAllText(path, json);
        }
        catch
        {
            // nicht kritisch
        }
    }

    // Ruhezustand: neutraler Knopf.
    private void ApplyButtonIdle()
    {
        if (_updBtn is null) return;
        _updBtn.Background = null;
        _updBtn.Foreground = Brush.Parse("#d6dae2");
    }

    // Anliegendes Update: rot, im Wechsel hell/dunkel — es soll auffallen.
    private void ApplyButtonAlert()
    {
        if (_updBtn is null) return;
        _updBtn.Background = Brush.Parse(_blinkOn ? "#d32f2f" : "#7f1d1d");
        _updBtn.Foreground = Brushes.White;
    }

    // Angebot: der Hub hat ein neueres Desktop-Paket.
    private async Task CheckForUpdateAsync()
    {
        try
        {
            var doc = await _host.GetAsync("/downloads");
            if (doc is null) return;
            if (!doc.RootElement.TryGetProperty("latest", out var latest)) return;
            if (!latest.TryGetProperty("desktop", out var dEl)) return;
            var have = AppVersion().TrimStart('v');
            var want = (dEl.GetString() ?? "").TrimStart('v');
            _updateReady = want.Length > 0 && CompareVersions(want, have) > 0;
            _wantVersion = want;
            if (_updBtn is not null)
            {
                _updBtn.Content = "Update";
                ToolTip.SetTip(_updBtn, _updateReady
                    ? $"Fassung {want} liegt im Hub bereit"
                    : "beim Hub nach einer neuen Fassung fragen");
                _blinkOn = false;
                if (_updateReady) _blink.Start(); else { _blink.Stop(); ApplyButtonIdle(); }
            }
            if (_updateReady) AddWorkerLine($"Update verfügbar: {have} → {want}");
        }
        catch { /* still */ }
    }

    // Vergleicht zwei Versionsnummern stückweise (1.2.10 > 1.2.9).
    private static int CompareVersions(string a, string b)
    {
        var pa = a.Split('.');
        var pb = b.Split('.');
        for (var i = 0; i < Math.Max(pa.Length, pb.Length); i++)
        {
            var na = i < pa.Length && int.TryParse(pa[i], out var x) ? x : 0;
            var nb = i < pb.Length && int.TryParse(pb[i], out var y) ? y : 0;
            if (na != nb) return na.CompareTo(nb);
        }
        return 0;
    }

    // Ein Knopf, kein Dateitausch von Hand: der Kern holt das Paket, beendet uns
    // und tauscht die laufende Datei (Windows erlaubt das Umbenennen im Betrieb).
    private async Task UpdateSelfAsync()
    {
        if (!_updateChecked)
        {
            _updateChecked = true;
            await CheckForUpdateAsync();
        }
        var exe = System.Environment.ProcessPath ?? "";
        if (exe.Length == 0) { AddWorkerLine("eigener Pfad nicht ermittelbar"); return; }

        AddWorkerLine("Update: hole Paket …");
        _host.StopIdleWatch();
        _host.StopWorker();
        // --yes: ohne das tauscht der Kern nicht, er zeigt nur an, was er täte.
        // --restart-args: die App startet nach dem Tausch mit denselben
        // Argumenten, mit denen sie vorher lief.
        var ownArgs = string.Join(" ", System.Environment.GetCommandLineArgs().Skip(1)
            .Select(a => a.Contains(' ') || a.Contains('"') ? "\"" + a.Replace("\"", "\\\"") + "\"" : a));
        var (code, output) = await _host.RunCoreAsync(
            new[] { "update", "--yes", "--desktop", exe, "--hub", _hubUrl,
                    "--restart-args", ownArgs },
            line => AddWorkerLine("  " + line));
        if (code != 0)
        {
            AddWorkerLine("Update abgebrochen — die App läuft weiter.");
            return;
        }
        AddWorkerLine("Update übernimmt — die App startet gleich neu.");
        await Task.Delay(600);
        Close();
    }

    /// <summary>Version dieses Programms, wie sie in der csproj steht.</summary>
    private static string AppVersion()
    {
        var asm = typeof(MainWindow).Assembly;
        var info = asm.GetCustomAttribute<System.Reflection.AssemblyInformationalVersionAttribute>()?.InformationalVersion;
        if (!string.IsNullOrWhiteSpace(info))
        {
            var plus = info.IndexOf('+');          // git-SHA abschneiden
            var clean = plus > 0 ? info[..plus] : info;
            if (!string.IsNullOrWhiteSpace(clean)) return clean;
        }
        return asm.GetName().Version?.ToString(3) ?? "0";
    }

    private string SelectedFile() => _files.SelectedItem as string ?? "";

    private async Task RefreshFilesAsync()
    {
        var doc = await _host.GetAsync("api/state");
        if (doc is null) return;
        using (doc)
        {
            if (!doc.RootElement.TryGetProperty("files", out var files) || files.ValueKind != JsonValueKind.Array) return;
            var names = files.EnumerateArray().Select(x => x.GetString()).Where(x => x is not null).Cast<string>().ToList();
            var current = SelectedFile();
            if (_files.ItemsSource is IEnumerable<string> existing && existing.SequenceEqual(names)) return;

            _files.ItemsSource = names;
            if (!string.IsNullOrEmpty(current) && names.Contains(current)) _files.SelectedItem = current;
            else if (names.Count > 0) _files.SelectedIndex = 0;
        }
        await Task.CompletedTask;
    }

    private void SetStatus(bool up, string text)
    {
        _statusText.Text = text;
        _statusPill.Background = Brush.Parse(up ? "#1f3b2f" : "#3a2b2b");
        _statusText.Foreground = Brush.Parse(up ? "#5cd39b" : "#f08b8b");
    }

    private void SetSteps(int active)
    {
        for (int i = 0; i < _steps.Length; i++)
        {
            int n = i + 1;
            var (dot, label) = _steps[i];
            bool done = n < active, current = n == active;
            dot.Foreground = n <= active ? Brush.Parse("#5cd39b") : Brush.Parse("#3b414d");
            label.Foreground = current ? Brushes.White : Brush.Parse(done ? "#7f8b9a" : "#8b93a5");
            label.FontWeight = current ? FontWeight.SemiBold : FontWeight.Normal;
        }
    }

    private async Task PickBundleAsync()
    {
        var top = TopLevel.GetTopLevel(this);
        if (top is null) return;
        var picked = await top.StorageProvider.OpenFilePickerAsync(new FilePickerOpenOptions
        {
            Title = "sesame-Bundle wählen",
            AllowMultiple = false,
            FileTypeFilter = new[]
            {
                new FilePickerFileType("sesame Bundle") { Patterns = new[] { "*.sesame" } },
            },
        });
        if (picked.Count == 0) return;

        var path = picked[0].TryGetLocalPath();
        if (path is null) { _hint.Text = "Datei hat keinen lokalen Pfad"; return; }

        var res = await _host.UploadBundleAsync(path);
        if (res is null) { _hint.Text = "Hochladen fehlgeschlagen: " + _host.LastError; return; }
        using (res)
        {
            var ok = res.RootElement.TryGetProperty("ok", out var okEl) && okEl.GetBoolean();
            if (!ok)
            {
                _hint.Text = res.RootElement.TryGetProperty("error", out var e) ? e.GetString() ?? "Fehler" : "Fehler";
                return;
            }
            var name = res.RootElement.TryGetProperty("file", out var f) ? f.GetString() : "";
            _hint.Text = name + " übernommen. Passphrase eingeben und verbinden.";
            await RefreshAsync();
            if (!string.IsNullOrEmpty(name)) _files.SelectedItem = name;
        }
    }

    private async Task ConnectAsync(bool interactive = true)
    {
        var file = SelectedFile();
        var pass = _pass.Text ?? "";
        if (string.IsNullOrEmpty(file)) { _hint.Text = "Erst ein Bundle wählen."; return; }
        // Leeres Feld ist erlaubt, wenn die Passphrase gemerkt ist — der Dienst
        // nimmt dann die gespeicherte.
        if (pass.Length == 0 && _remembered.Contains(file))
        {
            // nothing to type
        }
        else if (pass.Length < 8)
        {
            _hint.Text = "Die Passphrase hat mindestens 8 Zeichen.";
            return;
        }

        _hint.Text = "Tunnel wird aufgebaut …";
        _connect.IsEnabled = false;
        // SSH ist eine Entscheidung des Menschen am Rechner: steht es im
        // Bundle, wird genau einmal gefragt und die Antwort gemerkt. Erst dann
        // darf der Kern OpenSSH installieren und den Schlüssel hinterlegen.
        // Der Autostart fragt nicht — er verbindet ohne SSH und sagt Bescheid.
        var sshOk = false;
        var wantsSsh = await BundleWantsSshAsync(file, pass);
        if (wantsSsh)
        {
            if (_sshOkFor.Contains(file))
            {
                sshOk = true;
            }
            else if (interactive)
            {
                var ask = new ConfirmWindow("SSH auf diesem Rechner?",
                    "Dieses Bundle sieht SSH vor. Dafür wird auf diesem Rechner ein OpenSSH-Server eingerichtet und ein Zugriffsschlüssel hinterlegt, damit jemand aus dem Netz hier arbeiten kann. Erlaubst du das?");
                sshOk = await ask.ShowDialog<bool>(this);
                if (sshOk) _sshOkFor.Add(file);
                SaveSettings();
            }
        }
        // Das Bundle gibt Hub und Ziele vor. Die hier gespeicherte Adresse geht
        // nur als Rueckfall mit — der Kern setzt sie allein, wenn das Bundle
        // keine hat (alte Bundles). Sonst kein Heartbeat, obwohl alles laeuft.
        var res = await _host.PostAsync("api/up", new
        {
            path = Path.Combine(_host.BasePath, file),
            pass,
            remember = _remember.IsChecked == true,
            hub = _hubUrl,
            sshOk,
        });
        SaveSettings();
        if (res is null) { _hint.Text = "keine Antwort: " + _host.LastError; return; }
        using (res)
        {
            var ok = res.RootElement.TryGetProperty("ok", out var o) && o.GetBoolean();
            if (!ok)
            {
                var err = res.RootElement.TryGetProperty("error", out var e) ? e.GetString() : "unbekannt";
                _hint.Text = "Fehlgeschlagen: " + err;
            }
            else
            {
                // Der Kern sagt, an welchen Hub der Heartbeat geht — das Bundle
                // kennt ihn, und die Zeile macht sichtbar, ob einer gesetzt ist.
                var hubValue = res.RootElement.TryGetProperty("hub", out var h) ? (h.GetString() ?? "") : "";
                if (!string.IsNullOrEmpty(hubValue))
                {
                    _hubUrl = hubValue.TrimEnd('/');
                    SaveSettings();
                }
                var sshNote = !wantsSsh ? ""
                    : sshOk ? " SSH eingerichtet."
                    : interactive ? " SSH nicht eingerichtet (abgelehnt)."
                    : " SSH offen — bei nächster Verbindung von Hand freigeben.";
                _hint.Text = (string.IsNullOrEmpty(hubValue)
                    ? "Tunnel läuft. Kein Hub im Bundle — es wird kein Heartbeat gesendet."
                    : "Tunnel läuft. Heartbeat an " + hubValue + ".") + sshNote;
            }
        }
        await RefreshAsync();
    }

    /// <summary>
    /// Sieht das Bundle SSH vor? Die Antwort steckt im versiegelten Config-Teil —
    /// der Kern entsiegelt mit dem gemerkten Passwort, wenn keins mitkommt.
    /// </summary>
    private async Task<bool> BundleWantsSshAsync(string file, string pass)
    {
        var res = await _host.PostAsync("api/unseal", new { path = Path.Combine(_host.BasePath, file), pass });
        if (res is null) return false;
        using (res)
        {
            return res.RootElement.TryGetProperty("config", out var cfg)
                && cfg.ValueKind == JsonValueKind.Object
                && cfg.TryGetProperty("ssh", out var ssh)
                && ssh.TryGetProperty("enable", out var en)
                && en.ValueKind is JsonValueKind.True;
        }
    }

    /// <summary>
    /// Kleine Ja/Nein-Frage als Dialog. Wichtig für alles, was am Rechner etwas
    /// verändert (SSH einrichten) — der Mensch dort gibt das Okay, nicht der
    /// Auftrag.
    /// </summary>
    private sealed class ConfirmWindow : Window
    {
        public ConfirmWindow(string title, string text)
        {
            Title = title;
            Width = 480;
            SizeToContent = SizeToContent.Height;
            WindowStartupLocation = WindowStartupLocation.CenterOwner;
            CanResize = false;
            var body = new TextBlock { Text = text, TextWrapping = TextWrapping.Wrap, MaxWidth = 440 };
            var yes = new Button { Content = "Ja, einrichten" };
            var no = new Button { Content = "Nein" };
            yes.Click += (_, _) => Close(true);
            no.Click += (_, _) => Close(false);
            var buttons = new StackPanel
            {
                Orientation = Orientation.Horizontal, Spacing = 8,
                HorizontalAlignment = HorizontalAlignment.Right,
                Children = { no, yes },
            };
            Content = new StackPanel { Margin = new Thickness(16), Spacing = 14, Children = { body, buttons } };
        }
    }

    private sealed class ToolItem(string name, string label, bool installable, string defaultPath, bool present, string hint)
    {
        public string Name { get; } = name;
        public string Label { get; } = label;
        public bool Installable { get; } = installable;
        public string DefaultPath { get; } = defaultPath;
        public bool Present { get; } = present;
        public string Hint { get; } = hint;
        public override string ToString() => Label + (Present ? "" : "  — fehlt");
    }

    private Control BuildToolsCard()
    {
        var card = Card(new TextBlock { Text = "WERKZEUGE", Foreground = Brush.Parse("#8b93a5"), FontSize = 11, LetterSpacing = 1 });
        var panel = (StackPanel)card.Child!;
        panel.Children.Add(new TextBlock
        {
            Text = "Der Rechner meldet, was er hat. Installiert wird nur, was du hier auswählst — mit Pfad und Rückfrage.",
            Foreground = Brush.Parse("#6b7482"), FontSize = 12, TextWrapping = TextWrapping.Wrap, Margin = new Thickness(0, 6, 0, 0),
        });

        var r1 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 14, 0, 0) };
        r1.Children.Add(new TextBlock { Text = "Komponente:", Foreground = Brush.Parse("#8b93a5"), FontSize = 12, VerticalAlignment = VerticalAlignment.Center, Width = 100 });
        r1.Children.Add(_toolPick);
        var check = new Button { Content = "Status prüfen" };
        check.Click += async (_, _) => await RefreshToolsAsync();
        r1.Children.Add(check);
        panel.Children.Add(r1);

        var r2 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 10, 0, 0) };
        r2.Children.Add(new TextBlock { Text = "Zielordner:", Foreground = Brush.Parse("#8b93a5"), FontSize = 12, VerticalAlignment = VerticalAlignment.Center, Width = 100 });
        r2.Children.Add(_toolPath);
        var pickDir = new Button { Content = "Ordner…" };
        pickDir.Click += async (_, _) => await PickToolDirAsync();
        r2.Children.Add(pickDir);
        panel.Children.Add(r2);

        var r3 = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, Margin = new Thickness(0, 10, 0, 0) };
        _install.Click += async (_, _) => await InstallToolAsync();
        r3.Children.Add(_install);
        r3.Children.Add(_toolState);
        panel.Children.Add(r3);

        _toolList.Margin = new Thickness(0, 12, 0, 0);
        panel.Children.Add(_toolList);

        // Workflows werden im Chat auf dem NAS gepflegt, nicht hier: dort entstehen
        // die Anweisungen. Der Worker holt die Vorlage beim Auftrag aus dem Hub.
        panel.Children.Add(new TextBlock
        {
            Text = "ComfyUI-Workflows liegen im Hub und werden im Chat auf dem NAS angelegt oder geändert. Dieser Rechner führt sie nur aus.",
            Foreground = Brush.Parse("#6b7482"), FontSize = 12, TextWrapping = TextWrapping.Wrap, Margin = new Thickness(0, 16, 0, 0),
        });

        _toolPick.SelectionChanged += (_, _) =>
        {
            if (_toolPick.SelectedItem is not ToolItem t) return;
            _install.IsEnabled = t.Installable && !_toolsBusy;
            if (!string.IsNullOrWhiteSpace(t.DefaultPath) && string.IsNullOrWhiteSpace(_toolPath.Text))
                _toolPath.Text = t.DefaultPath;
            _toolState.Text = t.Hint;
        };

        // Der Reiter ist höher als das Fenster: Inhalt scrollt, damit die
        // Workflow-Zeilen nicht unten abgeschnitten werden.
        _ = RefreshToolsAsync();
        return card;
    }

    /// <summary>Liest den Werkzeugstand aus dem Kern und füllt Liste und Auswahl.</summary>
    // Der Zielordner ist für den Kern auch eine Suchwurzel: er merkt ihn sich,
    // damit eine bestehende Installation tiefer im Baum gefunden wird
    // (ComfyUI-Easy-Install legt den Programmordner mehrere Ebenen tiefer ab).
    private string _lastToolHint = "";

    private async Task RegisterToolHintAsync()
    {
        if (_toolPick.SelectedItem is not ToolItem t) return;
        var path = (_toolPath.Text ?? "").Trim();
        if (path.Length == 0) return;
        var key = t.Name + "|" + path;
        if (key == _lastToolHint) return;
        var (code, _) = await _host.RunCoreAsync(new[] { "tools", "hint", "--name", t.Name, "--path", path });
        if (code == 0) _lastToolHint = key;
    }

    private async Task RefreshToolsAsync()
    {
        // Erst den Zielordner als Suchhinweis melden, dann erkennen.
        await RegisterToolHintAsync();
        // Software-Liste vom Hub mitnehmen: sie bestimmt, was erkannt und
        // installiert wird. Ohne Hub greifen die eingebauten Regeln.
        var hub = _hubUrl;
        var toolArgs = new List<string> { "tools" };
        if (hub.Length > 0) { toolArgs.Add("--hub"); toolArgs.Add(hub); }
        var (code, output) = await _host.RunCoreAsync(toolArgs.ToArray());
        if (code != 0)
        {
            _toolState.Text = "Stand nicht lesbar: " + FirstLine(output);
            return;
        }
        try
        {
            using var doc = JsonDocument.Parse(output);
            var lines = new System.Text.StringBuilder();
            var items = new List<ToolItem>();
            var defaults = new Dictionary<string, string>
            {
                ["comfyui"] = @"C:\AI\ComfyUI",
                ["blender"] = @"C:\AI\Blender",
                ["ffmpeg"] = @"C:\AI\ffmpeg",
            };
            var labels = new Dictionary<string, string>
            {
                ["python"] = "Python",
                ["studio"] = "Studio-Skripte",
                ["comfyui"] = "ComfyUI",
                ["blender"] = "Blender",
                ["ffmpeg"] = "FFmpeg",
                ["git"] = "Git",
            };
            foreach (var t in doc.RootElement.GetProperty("tools").EnumerateArray())
            {
                var name = t.GetProperty("name").GetString() ?? "";
                var present = t.GetProperty("present").GetBoolean();
                var path = t.TryGetProperty("path", out var pEl) ? pEl.GetString() ?? "" : "";
                var version = t.TryGetProperty("version", out var vEl) ? vEl.GetString() ?? "" : "";
                var note = t.TryGetProperty("note", out var nEl) ? nEl.GetString() ?? "" : "";
                var installable = t.TryGetProperty("installable", out var iEl) && iEl.GetBoolean();
                var label = labels.GetValueOrDefault(name, name);

                lines.AppendLine($"{(present ? "da    " : "fehlt ")} {label,-18} {path}{(version != "" ? "  (" + version + ")" : "")}{(note != "" ? "  - " + note : "")}");
                var hint = t.TryGetProperty("hint", out var hEl) ? hEl.GetString() ?? "" : "";
                if (installable || present)
                    items.Add(new ToolItem(name, label, installable, defaults.GetValueOrDefault(name, ""), present, hint));
            }
            _toolList.Text = lines.ToString().TrimEnd();
            // Auswahl nur halten, wenn sie auch installierbar ist - sonst waere
            // "Installieren" beim Oeffnen immer grau.
            var keep = (_toolPick.SelectedItem as ToolItem) is { Installable: true } kept ? kept.Name : null;
            _toolPick.ItemsSource = items;
            // Vorschlag: das erste, was fehlt und installierbar ist — dafür ist der Knopf da.
            var again = items.FirstOrDefault(x => x.Name == keep)
                        ?? items.FirstOrDefault(x => !x.Present && x.Installable)
                        ?? items.FirstOrDefault(x => x.Installable)
                        ?? items.FirstOrDefault();
            if (again is not null) _toolPick.SelectedItem = again;
            _toolState.Text = "Stand aktualisiert";
        }
        catch (Exception ex)
        {
            _toolState.Text = "Antwort nicht verstanden: " + ex.Message;
        }
    }

    private async Task InstallToolAsync()
    {
        if (_toolPick.SelectedItem is not ToolItem t || !t.Installable || _toolsBusy) return;
        var path = (_toolPath.Text ?? "").Trim();
        if (path.Length == 0)
        {
            _toolState.Text = "Zielordner fehlt.";
            return;
        }
        var ok = await ConfirmAsync("Installieren?",
            $"{t.Label} wird nach\n{path}\n\ninstalliert. Das kann je nach Komponente mehrere hundert MB herunterladen.\nFortfahren?");
        if (!ok) return;

        _toolsBusy = true;
        _install.IsEnabled = false;
        _toolState.Text = "läuft … (Protokoll rechts)";
        AddWorkerLine($"» Installation: {t.Label} → {path}");
        var args = new List<string> { "tools", "install", "--name", t.Name, "--path", path, "--yes" };
        var installHub = _hubUrl;
        if (installHub.Length > 0) { args.Add("--hub"); args.Add(installHub); }
        var (code, _) = await _host.RunCoreAsync(args.ToArray(), line => Dispatcher.UIThread.Post(() => AddWorkerLine(line)));
        AddWorkerLine(code == 0 ? "» Installation fertig" : $"» Installation fehlgeschlagen (Code {code})");
        _toolsBusy = false;
        _install.IsEnabled = true;
        await RefreshToolsAsync();
    }

    private async Task PickToolDirAsync()
    {
        var top = TopLevel.GetTopLevel(this);
        if (top is null) return;
        var dirs = await top.StorageProvider.OpenFolderPickerAsync(new FolderPickerOpenOptions
        {
            Title = "Zielordner wählen",
            AllowMultiple = false,
        });
        if (dirs.Count > 0 && dirs[0].TryGetLocalPath() is { } local)
        {
            _toolPath.Text = local;
            _lastToolHint = "";            // neue Wahl, also neu melden
            await RegisterToolHintAsync();
            await RefreshToolsAsync();
        }
    }






    /// <summary>Einfache Ja/Nein-Rückfrage — Installationen und Löschvorgänge brauchen eine.</summary>
    private async Task<bool> ConfirmAsync(string title, string text)
    {
        var window = new Window
        {
            Title = title,
            Width = 520,
            SizeToContent = SizeToContent.Height,
            CanResize = false,
            Background = Brush.Parse("#0f1115"),
            WindowStartupLocation = WindowStartupLocation.CenterOwner,
        };
        var panel = new StackPanel { Margin = new Thickness(20), Spacing = 16 };
        panel.Children.Add(new TextBlock { Text = text, TextWrapping = TextWrapping.Wrap, Foreground = Brush.Parse("#d7dce4"), FontSize = 13 });
        var buttons = new StackPanel { Orientation = Orientation.Horizontal, Spacing = 10, HorizontalAlignment = HorizontalAlignment.Right };
        var no = new Button { Content = "Abbrechen" };
        var yes = new Button { Content = "Ja" };
        var result = false;
        no.Click += (_, _) => window.Close();
        yes.Click += (_, _) => { result = true; window.Close(); };
        buttons.Children.Add(no);
        buttons.Children.Add(yes);
        panel.Children.Add(buttons);
        window.Content = panel;
        await window.ShowDialog(this);
        return result;
    }

    private static string FirstLine(string s)
    {
        var line = (s ?? "").Trim();
        var nl = line.IndexOf('\n');
        return nl > 0 ? line[..nl] : line;
    }

    private void AddWorkerLine(string line)
    {
        // Wie der Kern: Zeitstempel vor die Zeile. So sehen Kern- und
        // Worker-Protokoll in derselben Form aus.
        _workerLines.Add(DateTime.Now.ToString("HH:mm:ss") + "  " + line);
        if (_workerLines.Count > 200) _workerLines.RemoveRange(0, _workerLines.Count - 200);
        _log.Text = string.Join("\n", _workerLines);
        _logScroll.ScrollToEnd();
        PushLogLine(line);
    }

    /// <summary>
    /// Hängt die Worker-Zeile zusätzlich ins Protokoll des Hubs, damit sie dort
    /// mit Zeitstempel neben den Auftragsereignissen steht. Feuer und Vergiss —
    /// ein nicht erreichbarer Hub darf das Fenster nicht aufhalten.
    /// </summary>
    private void PushLogLine(string line)
    {
        var hub = _hubUrl;
        if (hub.Length == 0 || !Uri.TryCreate(hub, UriKind.Absolute, out var uri)) return;
        var name = Environment.MachineName.ToLowerInvariant();
        _ = Task.Run(async () =>
        {
            try
            {
                using var http = new System.Net.Http.HttpClient { Timeout = TimeSpan.FromSeconds(5) };
                var body = JsonSerializer.Serialize(new { source = name, text = line });
                using var content = new System.Net.Http.StringContent(body, System.Text.Encoding.UTF8, "application/json");
                await http.PostAsync(uri.ToString().TrimEnd('/') + "/logs", content);
            }
            catch { /* Protokoll darf nie stören */ }
        });
    }

    private async Task PickWorkDirAsync()
    {
        var top = TopLevel.GetTopLevel(this);
        if (top is null) return;
        var dirs = await top.StorageProvider.OpenFolderPickerAsync(new FolderPickerOpenOptions
        {
            Title = "Arbeitsordner wählen",
            AllowMultiple = false,
        });
        if (dirs.Count == 0) return;
        var path = dirs[0].TryGetLocalPath();
        if (path is null) return;
        _work.Text = path;
        SaveSettings();
    }

    /// <summary>Läuft die Aufgabe in der Aufgabenplanung? (schtasks /query)</summary>
    private static bool TaskExists()
    {
        try
        {
            var p = Process.Start(new ProcessStartInfo("schtasks", $"/query /tn \"{TaskName}\"")
            {
                UseShellExecute = false, CreateNoWindow = true,
                RedirectStandardOutput = true, RedirectStandardError = true,
            });
            if (p is null) return false;
            p.WaitForExit(8000);
            return p.HasExited && p.ExitCode == 0;
        }
        catch
        {
            return false;
        }
    }

    private static (bool ok, string message) RunSchtasks(string args)
    {
        try
        {
            var p = Process.Start(new ProcessStartInfo("schtasks", args)
            {
                UseShellExecute = false, CreateNoWindow = true,
                RedirectStandardOutput = true, RedirectStandardError = true,
            });
            if (p is null) return (false, "schtasks nicht gestartet");
            var err = p.StandardError.ReadToEnd();
            p.WaitForExit(15000);
            return (p.HasExited && p.ExitCode == 0, (err ?? "").Trim());
        }
        catch (Exception ex)
        {
            return (false, ex.Message);
        }
    }

    private async Task ToggleAutostartAsync()
    {
        if (_suppressUi) return;
        var wanted = _boot.IsChecked == true;
        await Task.Yield();
        if (wanted)
        {
            var exe = Path.Combine(AppContext.BaseDirectory, "sesame-desktop.exe");
            if (!File.Exists(exe))
            {
                _suppressUi = true; _boot.IsChecked = false; _suppressUi = false;
                _hint.Text = "sesame-desktop.exe nicht gefunden — Autostart nicht möglich.";
                return;
            }
            var (ok, msg) = RunSchtasks($"/create /tn \"{TaskName}\" /tr \"\\\"{exe}\\\"\" /sc onlogon /rl highest /f");
            if (!ok)
            {
                _suppressUi = true; _boot.IsChecked = false; _suppressUi = false;
                _hint.Text = "Aufgabe konnte nicht angelegt werden: " + (msg == "" ? "unbekannter Fehler" : msg);
                return;
            }
            _hint.Text = $"Beim Anmelden wird die App gestartet (Aufgabe \"{TaskName}\").";
        }
        else
        {
            var (ok, msg) = RunSchtasks($"/delete /tn \"{TaskName}\" /f");
            if (!ok && TaskExists())
            {
                _suppressUi = true; _boot.IsChecked = true; _suppressUi = false;
                _hint.Text = "Aufgabe ließ sich nicht entfernen: " + msg;
                return;
            }
            _hint.Text = "Autostart entfernt.";
        }
        await Task.CompletedTask;
    }

    // Argumente für den Wächter — leer heißt "kein Wächter".
    private string IdleWatchArgs()
    {
        if (_idleOn.IsChecked != true) return "";
        if (!int.TryParse((_idleMin.Text ?? "").Trim(), out var m) || m <= 0) return "";
        var hub = _hubUrl;
        if (hub.Length == 0) return "";
        var args = $"idle-watch --hub \"{hub}\" --after {m}m";
        var file = SelectedFile();
        if (!string.IsNullOrEmpty(file))
        {
            args += $" --config \"{Path.Combine(_host.BasePath, file)}\"";
        }
        return args;
    }

    // Wendet den Schalter an, ohne den Worker anzufassen: nur der Wächter
    // startet oder endet.
    private async Task ApplyIdleWatchAsync()
    {
        var args = IdleWatchArgs();
        if (_accept.IsChecked == true && args.Length > 0)
        {
            if (!_host.IdleRunning)
            {
                if (_host.StartIdleWatch(args)) AddWorkerLine("Wächter gestartet · " + args);
            }
            _idleApplied = args;
        }
        else
        {
            if (_host.IdleRunning)
            {
                _host.StopIdleWatch();
                AddWorkerLine("Wächter gestoppt");
            }
            _idleApplied = "";
        }
        await Task.CompletedTask;
    }

    // Schalter/Zeit geändert: betrifft nur den Wächter, der Worker läuft weiter.
    private async Task RestartWorkerAsync()
    {
        if (IdleWatchArgs() == _idleApplied) return;
        await ApplyIdleWatchAsync();
    }

    private async Task ToggleWorkerAsync()
    {
        if (_accept.IsChecked == true)
        {
            var dir = (_work.Text ?? "").Trim();
            var hub = _hubUrl;
            if (dir.Length == 0)
            {
                _accept.IsChecked = false;
                _hint.Text = "Erst einen Arbeitsordner wählen — dort laufen die Aufträge.";
                AddWorkerLine("worker nicht gestartet: kein Arbeitsordner gewählt");
                return;
            }
            if (hub.Length == 0)
            {
                _accept.IsChecked = false;
                _hint.Text = "Ohne Hub kann der Rechner keine Aufträge holen — der Hub steht im Bundle, also erst verbinden.";
                AddWorkerLine("worker nicht gestartet: nicht mit dem Hub verbunden");
                return;
            }
            var file = SelectedFile();
            // Der Worker bekommt keine Zeitvorgabe: die Abschaltung macht der
            // Wächter daneben, damit ein Schalter den Worker nicht neu startet.
            // Die eigene Fassung mitgeben: der Hub zeigt dann Client *und* Desktop.
            // --desktop: sonst kennt der Hub den Ort der App nicht und kann sie
            // nicht mit aktualisieren (der Worker meldet sonst eine Werkzeugliste
            // ohne diesen Eintrag und überschreibt die der Oberfläche).
            var self = System.Environment.ProcessPath ?? "";
            var args = $"work --hub \"{hub}\" --dir \"{dir}\" --desktop-version {AppVersion()}";
            if (self.Length > 0)
                args += $" --desktop \"{self}\"";

            if (!string.IsNullOrEmpty(file))
            {
                args += $" --config \"{Path.Combine(_host.BasePath, file)}\"";
            }
            SaveSettings();
            if (_host.StartWorker(args))
            {
                _autoAccept = true;
                SaveSettings();
                AddWorkerLine($"worker gestartet · Ordner {dir} · Hub {hub}");
                _hint.Text = "Nimmt Aufträge an. Jeder Auftrag läuft in seinem eigenen Ordner unter dem Arbeitsordner.";
                await ApplyIdleWatchAsync();
            }
            else
            {
                _accept.IsChecked = false;
                _hint.Text = _host.LastError;
            }
        }
        else
        {
            _host.StopWorker();
            _host.StopIdleWatch();
            _idleApplied = "";
            _autoAccept = false;
            SaveSettings();
            AddWorkerLine("worker gestoppt");
            _hint.Text = "Keine Aufträge mehr annehmen.";
        }
        await Task.CompletedTask;
    }

    private async Task DisconnectAsync()
    {
        if (_accept.IsChecked == true) _accept.IsChecked = false;
        _hint.Text = "wird getrennt …";
        await _host.PostAsync("api/down", null);
        _pass.Text = "";
        await RefreshAsync();
        _hint.Text = "Getrennt.";
    }
}