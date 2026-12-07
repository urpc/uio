# Builds the pinned upstream http-arena/Http11Probe CLI without modifying any
# test cases. Used by uhttp/http11probe/run.sh when Docker is selected.
FROM mcr.microsoft.com/dotnet/sdk:10.0 AS build

ARG HTTP11PROBE_REPO=https://github.com/http-arena/Http11Probe.git
ARG HTTP11PROBE_COMMIT=d91311da62c48bf8985818545abc29069a882eb4

WORKDIR /src
RUN git init -q . \
    && git remote add origin "$HTTP11PROBE_REPO" \
    && git fetch -q --depth 1 origin "$HTTP11PROBE_COMMIT" \
    && git checkout -q FETCH_HEAD \
    && dotnet publish src/Http11Probe.Cli/Http11Probe.Cli.csproj -c Release -o /out --nologo -v quiet

FROM mcr.microsoft.com/dotnet/runtime:10.0
COPY --from=build /out /probe
ENV HOME=/tmp DOTNET_CLI_HOME=/tmp DOTNET_NOLOGO=1
ENTRYPOINT ["dotnet", "/probe/Http11Probe.Cli.dll"]
