// What the Stats page says, in both languages. Labels only.

import type { Strings } from "@/lib/i18n";

export interface StatsText {
  title: string;
  source: string;
  live: string;
  connecting: string;
  reconnecting: string;
  loading: string;
  readFailed: string;
  unavailable: string;
  updated: (time: string) => string;

  heap: string;
  sys: string;
  disk: string;
  goroutines: string;
  uptime: string;

  memory: string;
  heapInuse: string;
  stacks: string;
  released: string;
  gcCycles: string;
  gcPause: string;
  gomaxprocs: string;
  goVersion: string;

  records: string;
  record: Record<string, string>;

  storage: string;
  file: string;
  wal: string;
  database: string;
  pageSize: string;
  pages: string;
  freePages: string;

  build: string;
  version: string;
  backend: string;
  started: string;
  vectorIndex: string;
  dimensions: string;
  quantization: string;
  embedder: string;
  yes: string;
  no: string;
  none: string;
}

export const STATS_TEXT: Strings<StatsText> = {
  en: {
    title: "Stats",
    source: "Source",
    live: "Live",
    connecting: "Connecting",
    reconnecting: "Reconnecting",
    loading: "Loading",
    readFailed: "Could not read the stats",
    unavailable: "Not available from this source",
    updated: (time) => `Updated ${time}`,

    heap: "Live heap",
    sys: "Runtime memory",
    disk: "On disk",
    goroutines: "Goroutines",
    uptime: "Uptime",

    memory: "Memory",
    heapInuse: "Heap in use",
    stacks: "Stacks",
    released: "Released to OS",
    gcCycles: "GC cycles",
    gcPause: "GC pause total",
    gomaxprocs: "GOMAXPROCS",
    goVersion: "Go",

    records: "Records",
    record: {
      memories: "Memories",
      documents: "Documents",
      chunks: "Chunks",
      nodes: "Graph nodes",
      edges: "Graph edges",
      triples: "Triples",
      sessions: "Sessions",
      collections: "Collections",
    },

    storage: "Storage",
    file: "Database file",
    wal: "Write-ahead log",
    database: "Database",
    pageSize: "Page size",
    pages: "Pages",
    freePages: "Free pages",

    build: "Build",
    version: "Version",
    backend: "Backend",
    started: "Started",
    vectorIndex: "Vector index",
    dimensions: "Dimensions",
    quantization: "Quantization",
    embedder: "Embedder",
    yes: "Yes",
    no: "No",
    none: "None",
  },
  zh: {
    title: "统计",
    source: "数据源",
    live: "实时",
    connecting: "连接中",
    reconnecting: "重连中",
    loading: "加载中",
    readFailed: "读取统计失败",
    unavailable: "这个数据源不提供统计",
    updated: (time) => `更新于 ${time}`,

    heap: "存活堆",
    sys: "运行时内存",
    disk: "磁盘占用",
    goroutines: "协程",
    uptime: "运行时长",

    memory: "内存",
    heapInuse: "堆使用中",
    stacks: "栈",
    released: "已归还系统",
    gcCycles: "GC 次数",
    gcPause: "GC 暂停总计",
    gomaxprocs: "GOMAXPROCS",
    goVersion: "Go",

    records: "记录",
    record: {
      memories: "记忆",
      documents: "文档",
      chunks: "分块",
      nodes: "图谱节点",
      edges: "图谱边",
      triples: "三元组",
      sessions: "会话",
      collections: "集合",
    },

    storage: "存储",
    file: "数据库文件",
    wal: "预写日志",
    database: "数据库",
    pageSize: "页大小",
    pages: "页数",
    freePages: "空闲页",

    build: "构建",
    version: "版本",
    backend: "后端",
    started: "启动于",
    vectorIndex: "向量索引",
    dimensions: "维度",
    quantization: "量化",
    embedder: "嵌入模型",
    yes: "有",
    no: "无",
    none: "无",
  },
};
