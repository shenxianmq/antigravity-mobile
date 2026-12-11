package com.antigravity.mobile.ui.components

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class TextSelectionTokenizerTest {
    private fun texts(raw: String, g: InlineSelectionGranularity) =
        InlineSelectionTokenizer.tokenize(raw, g).map { it.text to it.isCode }

    @Test
    fun sentenceModeSplitsOnTerminalPunctuation() {
        assertEquals(
            listOf("第一句。" to false, "第二句！" to false, "Third one?" to false, "尾巴" to false),
            texts("第一句。第二句！Third one? 尾巴", InlineSelectionGranularity.SENTENCE)
        )
    }

    @Test
    fun wordModeSplitsOnCommasSpacesAndColons() {
        assertEquals(
            listOf("你好，" to false, "世界；" to false, "foo" to false, "bar:" to false, "baz" to false),
            texts("你好，世界；foo bar: baz", InlineSelectionGranularity.WORD)
        )
    }

    @Test
    fun urlPathAndInlineCodeStayAtomic() {
        val chunks = texts(
            "打开 https://example.com/a.b?x=1 查看 /usr/local/bin/tool 并运行 `make build` 即可。",
            InlineSelectionGranularity.WORD
        )
        assertTrue(("https://example.com/a.b?x=1" to true) in chunks)
        assertTrue(("/usr/local/bin/tool" to true) in chunks)
        assertTrue(("make build" to true) in chunks)
        assertEquals(listOf("打开", "查看", "并运行", "即可。"), chunks.filterNot { it.second }.map { it.first })
    }

    @Test
    fun commandLinesAreSingleCodeChunks() {
        val chunks = texts(
            "先执行：\n  git status --short\n$ docker compose up -d\npython3 -m pytest. ok",
            InlineSelectionGranularity.SENTENCE
        )
        assertEquals(
            listOf(
                "先执行：" to false,
                "git status --short" to true,
                "$ docker compose up -d" to true,
                "python3 -m pytest. ok" to true
            ),
            chunks
        )
    }

    @Test
    fun idsAreSequentialAndBlankInputYieldsNothing() {
        val chunks = InlineSelectionTokenizer.tokenize("a. b. c.\r\n\r\nd.", InlineSelectionGranularity.SENTENCE)
        assertEquals(listOf(0, 1, 2, 3), chunks.map { it.id })
        assertEquals(listOf("a.", "b.", "c.", "d."), chunks.map { it.text })
        assertTrue(InlineSelectionTokenizer.tokenize(" \n\t ", InlineSelectionGranularity.WORD).isEmpty())
    }
}
