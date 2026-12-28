import { apiClient } from './client';
import { parseSimilar } from './contracts';
import { record, string } from './admin';

/**
 * 详情页在线编辑影片 NFO 元数据的提交载荷。
 */
export interface MediaEditPayload {
  /** 影片番号（写入 `<num>` 标签）。 */
  number?: string;
  /** 影片标题（写入 `<title>` 标签）。 */
  title?: string;
  /** 发行年份（正整数，写入 `<year>` 标签）。 */
  year?: number;
  /** 影片剧情简介（写入 `<plot>` 标签）。 */
  plot?: string;
}

/**
 * 支持通过管理接口上传替换的本地图片资产类别。
 */
export type MediaImageKind = 'poster' | 'backdrop' | 'landscape';

/**
 * 媒体单条目管理与相似推荐接口封装。
 */
export const mediaApi = {
  /**
   * 查询与指定条目相似的影片推荐列表。
   *
   * @param id 影片条目 ID。
   * @param signal 请求取消信号。
   * @returns 最多 12 条相似影片条目。
   */
  async similar(id: string, signal: AbortSignal) {
    return parseSimilar(await apiClient.request(`/Items/${id}/Similar?Limit=12`, { auth: 'required', signal, timeoutMs: 5000 }));
  },
  /**
   * 重新扫描读取单个影片的 `.strm` 与 `.nfo` 文件并更新索引状态。
   *
   * @param id 影片数值 ID。
   * @returns 重读后的最新入库状态标识（如 `'success'`、`'pending'`）。
   */
  async reread(id: number) {
    return string(record(await apiClient.request(`/api/admin/items/${id}/reread`, { auth: 'required', method: 'POST', timeoutMs: 30_000 })).status);
  },
  /**
   * 删除指定影片的数据库索引、本地文件及关联网盘源。
   *
   * @param id 影片数值 ID。
   * @returns 请求完成 Promise。
   */
  remove: (id: number) => apiClient.request(`/api/admin/items/${id}`, { auth: 'required', method: 'DELETE', timeoutMs: 60_000 }),
  /**
   * 调用服务端 FFprobe 探测指定影片的音视频流与时长信息。
   *
   * @param id 影片数值 ID。
   * @param mediaSourceId 可选的 STRM 版本 MediaSourceId；省略时探测主来源。
   * @returns 探测得到的流媒体摘要记录。
   */
  async probe(id: number, mediaSourceId?: string) {
    const query = mediaSourceId ? `?MediaSourceId=${encodeURIComponent(mediaSourceId)}` : '';
    return record(record(await apiClient.request(`/api/admin/items/${id}/probe${query}`, { auth: 'required', method: 'POST', timeoutMs: 60_000 })).info);
  },
  /**
   * 标签级更新（或在缺失时创建）影片的 NFO 元数据字段。
   *
   * @param id 影片数值 ID。
   * @param payload 待更新的番号、标题、年份或简介字段。
   * @returns 更新后的状态标识。
   */
  async edit(id: number, payload: MediaEditPayload) {
    return string(record(await apiClient.request(`/api/admin/items/${id}`, {
      auth: 'required',
      method: 'PUT',
      json: payload,
      timeoutMs: 20_000,
    })).status);
  },
  /**
   * 上传图片文件并转存为影片本地 WebP 艺术图（海报、背景或横版缩略图）。
   *
   * @param id 影片数值 ID。
   * @param kind 目标图片类别（`'poster'` | `'backdrop'` | `'landscape'`）。
   * @param file 用户选择的本地图片文件。
   * @returns 上传落盘完成后的响应载荷。
   */
  async uploadImage(id: number, kind: MediaImageKind, file: File) {
    const form = new FormData();
    form.set('file', file);
    return apiClient.request(`/api/admin/items/${id}/images/${kind}`, {
      auth: 'required',
      method: 'POST',
      body: form,
      timeoutMs: 30_000,
    });
  },
};
