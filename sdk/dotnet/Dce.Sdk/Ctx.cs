// The DCE task contract for .NET.
//
// A DCE task is any program that reads its inputs from the directories in $DCE_INPUTS, writes
// into $DCE_OUT and exits 0 (see internal/contract in the DCE repo). With this SDK:
//
//     return DceTask.Run(ctx =>
//     {
//         var portfolio = ctx.ReadJson<Portfolio>("portfolio");   // <input>/portfolio.json
//         var shard = ctx.Param("shard", 0);                       // fan-out sets shard, shards
//         ...
//         ctx.WriteArrow("years", batch);                          // $DCE_OUT/years.arrow
//     });
//
// Data goes in Arrow IPC files (<key>.arrow), small results in JSON (<key>.json, snake_case).

using System.Collections;
using System.Diagnostics;
using System.Text.Json;
using System.Text.Json.Nodes;
using Apache.Arrow;
using Apache.Arrow.Ipc;

namespace Dce.Sdk;

/// <summary>One upstream task and the directory holding its outputs.</summary>
public sealed record Input(string Name, string Dir);

/// <summary>One task attempt, as the contract describes it.</summary>
public sealed class Ctx
{
    /// <summary>The contract's environment variables. internal/contract defines them; the test
    /// fixture sdk/contract.json keeps this class in step.</summary>
    public static class Env
    {
        /// <summary>The run's short internal id.</summary>
        public const string RunId = "DCE_RUN_ID";
        /// <summary>The DagRun's name.</summary>
        public const string RunName = "DCE_RUN_NAME";
        /// <summary>This task's name, e.g. simulate-3.</summary>
        public const string Task = "DCE_TASK";
        /// <summary>The attempt number, from 1.</summary>
        public const string Attempt = "DCE_ATTEMPT";
        /// <summary>"cpu" or "gpu".</summary>
        public const string Device = "DCE_DEVICE";
        /// <summary>JSON object: upstream task to its output directory, in dependency order.</summary>
        public const string Inputs = "DCE_INPUTS";
        /// <summary>JSON object: the node's params.</summary>
        public const string Params = "DCE_PARAMS";
        /// <summary>This attempt's output directory.</summary>
        public const string Out = "DCE_OUT";
    }

    /// <summary>JSON as the other SDKs write it: snake_case names, indented.</summary>
    public static readonly JsonSerializerOptions Json = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower,
        PropertyNameCaseInsensitive = true,
        WriteIndented = true,
    };

    private readonly Stopwatch _clock = Stopwatch.StartNew();

    /// <summary>The run's short internal id.</summary>
    public string RunId { get; init; } = "local";
    /// <summary>The DagRun's name; RunId is the short internal id.</summary>
    public string RunName { get; init; } = "local";
    /// <summary>This task's name, e.g. simulate-3.</summary>
    public string Task { get; init; } = "local";
    /// <summary>The attempt number, from 1.</summary>
    public int Attempt { get; init; } = 1;
    /// <summary>"cpu" or "gpu".</summary>
    public string Device { get; init; } = "cpu";
    /// <summary>The node's params; fan-out adds shard and shards.</summary>
    public JsonObject Params { get; init; } = new();
    /// <summary>Upstream outputs, in dependency order.</summary>
    public IReadOnlyList<Input> Inputs { get; init; } = [];
    /// <summary>This attempt's output directory.</summary>
    public string Out { get; init; } = "out";

    /// <summary>The contract from the process environment.</summary>
    public static Ctx FromEnvironment() =>
        FromDictionary(Environment.GetEnvironmentVariables().Cast<DictionaryEntry>()
            .ToDictionary(e => (string)e.Key, e => (string?)e.Value ?? ""));

    /// <summary>The contract from <paramref name="env"/>; missing values get local-run defaults.</summary>
    public static Ctx FromDictionary(IReadOnlyDictionary<string, string> env)
    {
        string Get(string key, string fallback) => env.TryGetValue(key, out var v) ? v : fallback;
        return new Ctx
        {
            RunId = Get(Env.RunId, "local"),
            RunName = Get(Env.RunName, "local"),
            Task = Get(Env.Task, "local"),
            Attempt = int.Parse(Get(Env.Attempt, "1")),
            Device = Get(Env.Device, "cpu"),
            Params = JsonNode.Parse(Get(Env.Params, "{}"))?.AsObject() ?? new JsonObject(),
            Inputs = ParseInputs(Get(Env.Inputs, "{}")),
            Out = Get(Env.Out, "out"),
        };
    }

    private static List<Input> ParseInputs(string json)
    {
        using var doc = JsonDocument.Parse(json);  // EnumerateObject keeps the document's order
        return doc.RootElement.EnumerateObject().Select(p => new Input(p.Name, p.Value.GetString()!)).ToList();
    }

    /// <summary>The node's param <paramref name="name"/> as a T, or <paramref name="fallback"/>.</summary>
    public T Param<T>(string name, T fallback) =>
        Params.TryGetPropertyValue(name, out var node) && node is not null ? node.Deserialize<T>(Json)! : fallback;

    // ------------------------------------------------------------------------------- inputs

    /// <summary>The directory of upstream task <paramref name="dep"/>.</summary>
    public string Input(string dep) =>
        Inputs.FirstOrDefault(i => i.Name == dep)?.Dir
        ?? throw new KeyNotFoundException($"no input '{dep}'; inputs: {InputNames}");

    /// <summary>The path of <paramref name="fileName"/> in the one input that has it.</summary>
    public string Find(string fileName)
    {
        var hits = FindAll(fileName);
        return hits.Count == 1 ? hits[0] : throw new FileNotFoundException(
            $"{fileName}: found in {hits.Count} inputs, expected 1 (use Input(dep)); inputs: {InputNames}");
    }

    /// <summary><paramref name="fileName"/> from every input that has it (a fan-in), in dependency order.</summary>
    public IReadOnlyList<string> FindAll(string fileName) =>
        Inputs.Select(i => Path.Combine(i.Dir, fileName)).Where(File.Exists).ToList();

    private string InputNames => string.Join(", ", Inputs.Select(i => i.Name));

    /// <summary>&lt;key&gt;.json from the one input that has it.</summary>
    public T ReadJson<T>(string key) =>
        JsonSerializer.Deserialize<T>(File.ReadAllText(Find($"{key}.json")), Json)!;

    /// <summary>Every record batch of &lt;key&gt;.arrow from the one input that has it.</summary>
    public IReadOnlyList<RecordBatch> ReadArrow(string key) => ReadArrowFile(Find($"{key}.arrow"));

    /// <summary>&lt;key&gt;.arrow from every input that has it (a fan-in): one list of batches per input.</summary>
    public IReadOnlyList<IReadOnlyList<RecordBatch>> ReadArrowAll(string key) =>
        FindAll($"{key}.arrow").Select(ReadArrowFile).ToList();

    /// <summary>Every record batch of an Arrow IPC file.</summary>
    public static IReadOnlyList<RecordBatch> ReadArrowFile(string path)
    {
        using var reader = new ArrowFileReader(File.OpenRead(path));
        var batches = new List<RecordBatch>();
        while (reader.ReadNextRecordBatch() is { } batch)
            batches.Add(batch);
        return batches;
    }

    // ------------------------------------------------------------------------------ outputs

    /// <summary>Where output file <paramref name="name"/> goes; the output directory is created on first use.</summary>
    public string PathFor(string name)
    {
        Directory.CreateDirectory(Out);
        return Path.Combine(Out, name);
    }

    /// <summary>Writes <paramref name="value"/> to &lt;key&gt;.json.</summary>
    public string WriteJson(string key, object value) =>
        WriteText($"{key}.json", JsonSerializer.Serialize(value, Json));

    /// <summary>Writes any text output file.</summary>
    public string WriteText(string name, string text)
    {
        var path = PathFor(name);
        File.WriteAllText(path, text);
        return path;
    }

    /// <summary>Writes record batches, all with the same schema, to &lt;key&gt;.arrow.</summary>
    public string WriteArrow(string key, params RecordBatch[] batches)
    {
        if (batches.Length == 0)
            throw new ArgumentException($"{key}.arrow: no record batches to write", nameof(batches));
        var path = PathFor($"{key}.arrow");
        using var stream = File.Create(path);
        using var writer = new ArrowFileWriter(stream, batches[0].Schema);
        foreach (var batch in batches)
            writer.WriteRecordBatch(batch);
        writer.WriteEnd();
        return path;
    }

    /// <summary>Prints a line prefixed with the run, task, attempt and elapsed time.</summary>
    public void Log(string message) =>
        Console.WriteLine($"[{RunId}/{Task}#{Attempt} {_clock.Elapsed.TotalSeconds,6:F2}s] {message}");
}

/// <summary>Runs one task under the contract.</summary>
public static class DceTask
{
    /// <summary>Runs <paramref name="task"/> and returns the exit code: 0 on success, 1 if it threw
    /// (a failed attempt, which DCE may retry). Use it as the whole of Main.</summary>
    public static int Run(Action<Ctx> task) =>
        RunAsync(ctx => { task(ctx); return System.Threading.Tasks.Task.CompletedTask; }).GetAwaiter().GetResult();

    /// <summary>The async form of <see cref="Run"/>.</summary>
    public static async Task<int> RunAsync(Func<Ctx, Task> task)
    {
        Ctx ctx;
        try
        {
            ctx = Ctx.FromEnvironment();
        }
        catch (Exception e) when (e is JsonException or FormatException)
        {
            Console.Error.WriteLine($"dce: bad task environment: {e.Message}");
            return 1;
        }
        ctx.Log($"start on {ctx.Device}, inputs [{string.Join(", ", ctx.Inputs.Select(i => i.Name))}]");
        try
        {
            await task(ctx);
        }
        catch (Exception e)
        {
            Console.Error.WriteLine(e);
            ctx.Log("FAILED");
            return 1;
        }
        ctx.Log("done");
        return 0;
    }
}
