package cli

import (
	"context"
	"encoding/json"

	"github.com/ZeroPointSix/metamcp-cli/internal/output"
)

// Filter at the gateway: the unfiltered catalog can be several MiB. Only
// exact or unambiguous normalized spellings may select a schema.
const portalSearch = `
const all = await codemode.tools();
const fold = s => s.toLowerCase().replace(/[-._]+/g,"_");
const server = t => t.rawName ? t.rawName.split("_")[0] : t.name.split(/[_-]/)[0];
const choose = (list, name) => {
  const exact = list.filter(s => s === name);
  return exact.length ? exact : list.filter(s => fold(s) === fold(name));
};
const reply = tools => {
  const result = {count:tools.length, total, tools};
  const text = JSON.stringify(result);
  if (text.length > 24000) return {truncated:true,originalLength:text.length};
  return JSON.stringify(result,null,2).length > 24000 ? text : result;
};
let total = 0;
if (q.names) {
  const names = all.map(t => t.name);
  const items = [];
  for (const name of q.names) {
    const matches = choose(names, name);
    if (matches.length !== 1) {
      // Bigrams give useful typo suggestions without a full fuzzy search.
      const key = fold(name).slice(0,128);
      const pairs = Array.from({length:Math.max(0,key.length-1)},(_,i)=>key.slice(i,i+2));
      const score = s => pairs.filter(p => fold(s).includes(p)).length / (key.length+s.length);
      const near = matches.length ? matches : names.map(n=>[n,score(n)])
        .filter(x=>x[1]>0.15).sort((a,b)=>b[1]-a[1]).map(x=>x[0]);
      return {missing:name,suggestions:near.slice(0,5)};
    }
    items.push(all.find(t=>t.name===matches[0]));
  }
  total = items.length;
  return reply(items);
}
let tools = all;
if (q.category) {
  const categories = [...new Set(all.map(server))];
  const matches = choose(categories,q.category);
  if (matches.length !== 1) return {categories};
  tools = all.filter(t => server(t) === matches[0]);
}
if (q.words?.length) {
  const words = q.words.map(fold), phrase = words.join("_");
  const ranked = tools.map(t => {
    const name=fold(t.name), text=name+" "+fold(t.description || "");
    const hits=words.filter(w=>text.includes(w)).length;
    const inName=words.filter(w=>name.includes(w)).length;
    const rank=name===phrase ? 3 : name.endsWith("_"+phrase) ? 2 : name.includes(phrase) ? 1 : 0;
    return {t,hits,inName,rank};
  }).filter(x=>x.hits>0);
  const full=ranked.filter(x=>x.hits===words.length);
  tools=(full.length ? full : ranked).sort((a,b)=>b.hits-a.hits || b.rank-a.rank || b.inName-a.inName || a.t.name.localeCompare(b.t.name)).map(x=>x.t);
}
total = tools.length;
return reply(tools.slice(0,q.limit || undefined).map(t=>({name:t.name,description:t.description})));`

type portalList struct {
	Tools []json.RawMessage `json:"tools"`
	Count int               `json:"count"`
	Total int               `json:"total"`
}

func portalCatalog(ctx context.Context, sess remoteSession, search string, q query) *output.Result {
	// Only split read-only schema requests. If one schema alone exceeds the
	// portal budget, report the limit instead of returning a partial list.
	if len(q.Names) > 8 {
		return splitSchemas(ctx, sess, search, q.Names)
	}
	data, err := json.Marshal(q)
	if err != nil {
		return output.Fail(err)
	}
	code := "async () => { const q = " + string(data) + ";\n" + portalSearch + "\n}"
	res := portalStatus(sess.Call(ctx, search, map[string]string{"code": code}))
	var result struct {
		portalList
		Categories, Suggestions []string
		Missing                 string
		Truncated               bool
		OriginalLength          int
	}
	if res.OK {
		if json.Unmarshal(res.Data, &result) != nil {
			return output.Fail(output.New(output.CodeProtocol, "invalid portal catalog response"))
		}
		switch {
		case result.Truncated:
			res = portalLimit(result.OriginalLength)
		case result.Categories != nil:
			return output.Fail(unknownCategory(q.Category, result.Categories))
		case result.Missing != "":
			e := output.Newf(output.CodeToolNotFound, "no unique portal child tool %q; request facade schemas separately", result.Missing)
			e.Suggestions = result.Suggestions
			return output.Fail(e)
		case result.Tools == nil || result.Count != len(result.Tools) || (len(q.Names) > 0 && len(result.Tools) != len(q.Names)):
			return output.Fail(output.New(output.CodeProtocol, "incomplete portal catalog response"))
		}
	}
	if res.Error != nil && res.Error.Code == output.CodeOutputLimit && len(q.Names) > 1 {
		return splitSchemas(ctx, sess, search, q.Names)
	}
	return res
}

func splitSchemas(ctx context.Context, sess remoteSession, search string, names []string) *output.Result {
	mid := len(names) / 2
	tools := make([]json.RawMessage, 0, len(names))
	for _, part := range [][]string{names[:mid], names[mid:]} {
		if ctx.Err() != nil {
			return ipcErrResult(ctx.Err())
		}
		res := portalCatalog(ctx, sess, search, query{Names: part})
		if !res.OK {
			return res
		}
		var batch portalList
		if err := json.Unmarshal(res.Data, &batch); err != nil {
			return output.Fail(err)
		}
		tools = append(tools, batch.Tools...)
	}
	return output.SuccessValue(portalList{Tools: tools, Count: len(tools), Total: len(tools)})
}
