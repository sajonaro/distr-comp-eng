using System.Text.Json;
using Apache.Arrow;
using Dce.Sdk;
using Xunit;

namespace Dce.Sdk.Tests;

public class CtxTests
{
    /// <summary>sdk/contract.json: the environment the driver sets, written by the driver's tests (internal/contract).</summary>
    private static JsonElement Fixture()
    {
        for (var dir = new DirectoryInfo(AppContext.BaseDirectory); dir is not null; dir = dir.Parent)
        {
            var path = Path.Combine(dir.FullName, "contract.json");
            if (File.Exists(path))
                return JsonDocument.Parse(File.ReadAllText(path)).RootElement;
        }
        throw new FileNotFoundException("sdk/contract.json not found above " + AppContext.BaseDirectory);
    }

    private static string Temp() => Directory.CreateTempSubdirectory("dce-sdk-").FullName;

    [Fact]
    public void ReadsTheContractTheDriverSets()
    {
        var f = Fixture();
        var env = f.GetProperty("env").EnumerateObject().ToDictionary(p => p.Name, p => p.Value.GetString()!);
        var e = f.GetProperty("expect");
        var ctx = Ctx.FromDictionary(env);

        Assert.Equal(e.GetProperty("run_id").GetString(), ctx.RunId);
        Assert.Equal(e.GetProperty("run_name").GetString(), ctx.RunName);
        Assert.Equal(e.GetProperty("task").GetString(), ctx.Task);
        Assert.Equal(e.GetProperty("attempt").GetInt32(), ctx.Attempt);
        Assert.Equal(e.GetProperty("device").GetString(), ctx.Device);
        Assert.Equal(e.GetProperty("out").GetString(), ctx.Out);
        var expected = e.GetProperty("inputs").EnumerateArray()     // dependency order, not alphabetical
            .Select(pair => new Input(pair[0].GetString()!, pair[1].GetString()!));
        Assert.Equal(expected, ctx.Inputs);
        Assert.Equal(3, ctx.Param("shard", -1));
        Assert.Equal([0.99, 0.995], ctx.Param<double[]>("levels", []));
        Assert.Equal("default", ctx.Param("nope", "default"));
    }

    private record Portfolio(int Seed, int SimulatedYears);

    [Fact]
    public void ArrowAndJsonRoundTripBetweenTasks()
    {
        var root = Temp();
        var up = new Ctx { Out = Path.Combine(root, "up") };
        var batch = new RecordBatch.Builder()
            .Append("gross", false, col => col.Double(a => a.AppendRange([1.0, 2.0, 3.0])))
            .Build();
        up.WriteArrow("years", batch);
        up.WriteJson("portfolio", new Portfolio(7, 400_000));
        Assert.Contains("\"simulated_years\": 400000", File.ReadAllText(Path.Combine(up.Out, "portfolio.json")));
        Assert.Throws<ArgumentException>(() => up.WriteArrow("empty"));

        var down = new Ctx { Inputs = [new Input("up", up.Out)] };
        var read = Assert.Single(down.ReadArrow("years"));
        Assert.Equal(3, read.Length);
        Assert.Equal(3.0, ((DoubleArray)read.Column("gross")).GetValue(2));
        Assert.Equal(new Portfolio(7, 400_000), down.ReadJson<Portfolio>("portfolio"));
    }

    [Fact]
    public void FindRefusesAmbiguityAndFanInKeepsOrder()
    {
        var root = Temp();
        var inputs = new[] { "b", "a" }.Select(name =>
        {
            var task = new Ctx { Out = Path.Combine(root, name) };
            task.WriteJson("x", name);
            return new Input(name, task.Out);
        }).ToList();
        var ctx = new Ctx { Inputs = inputs };

        Assert.Throws<FileNotFoundException>(() => ctx.Find("x.json"));
        Assert.Equal(["b", "a"], ctx.FindAll("x.json").Select(p => Path.GetFileName(Path.GetDirectoryName(p))));
        Assert.Equal(inputs[1].Dir, ctx.Input("a"));
        Assert.Throws<KeyNotFoundException>(() => ctx.Input("zzz"));
    }

    [Fact]
    public void RunTurnsExceptionsIntoExitCodes()
    {
        Environment.SetEnvironmentVariable(Ctx.Env.Out, Temp());
        Assert.Equal(0, DceTask.Run(_ => { }));
        Assert.Equal(1, DceTask.Run(_ => throw new InvalidOperationException("boom")));
        Environment.SetEnvironmentVariable(Ctx.Env.Params, "{not json");
        Assert.Equal(1, DceTask.Run(_ => { }));
        Environment.SetEnvironmentVariable(Ctx.Env.Params, null);
    }
}
